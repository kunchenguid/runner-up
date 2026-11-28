package agent

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/kunchenguid/runner-up/internal/config"
	"github.com/kunchenguid/runner-up/internal/testrun"
)

// Intent (AGENTS.md: "Every runner starts with the fork guard as its
// job-started hook unless allowForkPullRequests is set"; the audit before
// sharing runner-up found this wiring written six times in four languages
// and asked for one launch path with one test over every place kind): for
// every provider, what its place is handed - docker's arguments, the host
// runner's environment, the shell a VM or clone runs, the Linux guest
// program, the account job's start script - sets the fork guard as the hook
// exactly when forks are not allowed, and carries the place's size.
func TestEveryPlaceStartsItsRunnerWithTheForkGuardUnlessForksAreAllowed(t *testing.T) {
	handed := map[string]func(a *AgentRun, l runnerLaunch) string{
		config.ProviderDocker: func(a *AgentRun, l runnerLaunch) string {
			return strings.Join(dockerArgs(a, l, filepath.Join(a.Dir(), "fork-guard.sh")), "\n")
		},
		config.ProviderHost: func(a *AgentRun, l runnerLaunch) string {
			return strings.Join(hostEnv(os.Environ(), l, "", filepath.Join(a.Dir(), "tool-cache")), "\n")
		},
		config.ProviderKVM:  func(a *AgentRun, l runnerLaunch) string { return kvmScript(l) },
		config.ProviderTart: func(a *AgentRun, l runnerLaunch) string { return tartScript(l) },
		config.ProviderAccount: func(a *AgentRun, l runnerLaunch) string {
			return string(accountJobFiles(`C:\runner-up\cache\actions-runner-win-x64-2.338.1.zip`, runnerWindowsSHA256["x64"], a.Self,
				JobRequest{Cores: a.Cores, MemoryMB: a.MemoryMB, AllowForks: a.AllowForks})[startFile])
		},
		config.ProviderHyperV:    linuxGuestHanded,
		config.ProviderContainer: linuxGuestHanded,
	}
	for _, name := range config.Providers {
		render, ok := handed[name]
		if !ok {
			t.Errorf("provider %s has no row: say what its place is handed", name)
			continue
		}
		p, err := providerFor(name)
		if err != nil {
			t.Fatal(err)
		}
		for _, allow := range []bool{false, true} {
			a := &AgentRun{Provider: name, Place: "mini-1", Cores: 3, MemoryMB: 6144, AllowForks: allow,
				StateDir: t.TempDir(), Self: "/usr/local/bin/runner-up"}
			l := p.launch(a)
			text := render(a, l)
			if strings.Contains(text, hookVar) == allow {
				t.Errorf("%s, forks allowed %v: the hook is set %v in what the place is handed:\n%s", name, allow, !allow, text)
			}
			if got := slices.Contains(l.Env, hookVar+"="+l.Hook); got == allow {
				t.Errorf("%s, forks allowed %v: the runner's variables %v", name, allow, l.Env)
			}
			if allow && (l.Hook != "" || l.Guard != "") {
				t.Errorf("%s allows forks but still has a fork guard at %q: %q", name, l.Hook, l.Guard)
			}
			// The hook file runs runner-up's fork guard, or the Linux guest
			// program's, which decides as it does.
			if !allow && !strings.Contains(l.Guard, " fork-guard") && !strings.Contains(l.Guard, "guest.py guard") {
				t.Errorf("%s's hook at %q runs no fork guard: %q", name, l.Hook, l.Guard)
			}
			if !allow && !strings.Contains(text, "fork-guard.") {
				t.Errorf("%s's place is not handed its hook file:\n%s", name, text)
			}
			for _, want := range []string{"RUNNER_UP_CORES", "RUNNER_UP_MEMORY_MB", "6144"} {
				if !strings.Contains(text, want) {
					t.Errorf("%s's place is not handed its size (%s):\n%s", name, want, text)
				}
			}
		}
	}
}

func linuxGuestHanded(a *AgentRun, l runnerLaunch) string {
	g, err := linuxGuest("x64", l)
	if err != nil {
		return err.Error()
	}
	return g
}

// Intent (the audit's finding that a new provider meant edits in five or
// more spots, Apple container places among them with no readiness check):
// `agent probe` answers for every provider this machine can run, and a Mac
// answers for Apple container places too, from the container tool's own
// status.
func TestProbeAnswersForEveryProviderOfItsSystem(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("reads a Unix machine's providers")
	}
	dir := t.TempDir()
	tool := filepath.Join(dir, "container")
	t.Setenv("PATH", dir)
	for _, tc := range []struct {
		status string
		want   string
	}{
		{"#!/bin/sh\necho 'status running'\n", "ok"},
		{"#!/bin/sh\necho 'Error: apiserver is not running' >&2\nexit 1\n", "Apple's container service is not running (container system start): Error: apiserver is not running"},
	} {
		os.WriteFile(tool, []byte(tc.status), 0o755)
		pr := probe()
		for _, name := range config.Providers {
			got := pr.Ready(name)
			if slices.Contains(config.WindowsProviders, name) != (got == "") {
				t.Errorf("a %s machine answered %q for %s", runtime.GOOS, got, name)
			}
		}
		want := tc.want
		if runtime.GOOS != "darwin" {
			want = "Apple's container tool runs only on macOS"
		}
		if pr.Container != want {
			t.Errorf("with container system status %q, the probe said %q, want %q", tc.status, pr.Container, want)
		}
	}
	os.Remove(tool)
	if got := probe().Container; runtime.GOOS == "darwin" && !strings.HasPrefix(got, "Apple's container tool is not installed") {
		t.Errorf("without the container tool the probe said %q", got)
	}
}

// Docker mounts the native agent on Linux and the embedded guest program on a
// Mac, always read-only. Allowing forks mounts neither guard nor hook.
func TestDockerPlaceMountsItsForkGuard(t *testing.T) {
	for _, goos := range []string{"linux", "darwin"} {
		for _, allow := range []bool{false, true} {
			a := &AgentRun{Place: "mini-1", Cores: 1, MemoryMB: 2048, AllowForks: allow, StateDir: t.TempDir(), Self: filepath.Join("opt", "bin", "runner-up")}
			l := dockerLaunch(a, goos)
			hook := filepath.Join(a.Dir(), "fork-guard.sh")
			args := strings.Join(dockerArgsForOS(a, l, hook, goos), "\n")
			guard := a.Self + ":" + dockerGuest + "/runner-up:ro"
			expectedHook := ForkGuardHook(dockerGuest + "/runner-up")
			if goos == "darwin" {
				guard = filepath.Join(a.Dir(), "guest.py") + ":" + dockerGuest + "/guest.py:ro"
				expectedHook = linuxGuestGuard
			}
			if strings.Contains(args, guard) == allow || strings.Contains(args, hook+":"+l.Hook+":ro") == allow {
				t.Errorf("%s allow=%v: unexpected guard mounts: %s", goos, allow, args)
			}
			if !allow && l.Guard != expectedHook {
				t.Errorf("%s hook = %q", goos, l.Guard)
			}
			if allow && (l.Hook != "" || l.Guard != "") {
				t.Errorf("%s still has a hook", goos)
			}
		}
	}
}

// The Mac Docker guard comes from the agent, works without a Linux binary
// beside it, and refuses a fork while accepting a same-repository job.
func TestMacDockerUsesEmbeddedGuard(t *testing.T) {
	py := python(t)
	a := &AgentRun{Place: "mini-1", Cores: 1, MemoryMB: 2048, StateDir: t.TempDir(), Self: filepath.Join(t.TempDir(), "runner-up")}
	if err := os.MkdirAll(a.Dir(), 0o700); err != nil {
		t.Fatal(err)
	}
	hook := filepath.Join(a.Dir(), "fork-guard.sh")
	l := dockerLaunch(a, "darwin")
	if err := prepareDockerGuard(a, l, hook, "darwin"); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(hook)
	if err != nil || string(b) != linuxGuestGuard {
		t.Fatalf("hook = %q, %v", b, err)
	}
	guest := filepath.Join(a.Dir(), "guest.py")
	for _, tc := range []struct {
		file    string
		allowed bool
	}{
		{"pull-request-527-same-repo.json", true}, {"pull-request-521-fork.json", false}, {"garbage.txt", false},
	} {
		cmd := testrun.Command(t, py, "-I", guest, "guard")
		cmd.Env = append(os.Environ(), "GITHUB_EVENT_PATH="+event(tc.file), "GITHUB_EVENT_NAME=pull_request")
		out, err := cmd.CombinedOutput()
		if (err == nil) != tc.allowed {
			t.Errorf("%s: output %q, error %v", tc.file, out, err)
		}
	}
}

//go:build darwin

package agent

import (
	"bytes"
	"context"
	"io"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kunchenguid/runner-up/internal/testrun"
)

func hasSleepAssertion(t *testing.T, kind, marker string) bool {
	t.Helper()
	out, err := testrun.Command(t, "/usr/bin/pmset", "-g", "assertions").CombinedOutput()
	if err != nil {
		t.Fatalf("pmset -g assertions: %v", err)
	}
	var inKind bool
	for _, line := range strings.Split(string(out), "\n") {
		if strings.Contains(line, "(caffeinate):") {
			inKind = strings.Contains(line, kind)
		} else if !strings.HasPrefix(line, "\t") {
			inKind = false
		}
		if inKind && strings.Contains(line, marker) {
			return true
		}
	}
	return false
}

// Intent (README, "Macs"): keepAwake holds macOS idle and system sleep
// assertions tied to the current process while active, and releases both as
// soon as its stop function is called.
func TestKeepAwakeHoldsAndReleasesSleepAssertion(t *testing.T) {
	if _, err := os.Stat(keepAwakeProgram); err != nil {
		t.Skip("no caffeinate")
	}
	marker := "Created for PID: " + strconv.Itoa(os.Getpid()) + "."
	stop := keepAwake()
	defer stop()

	waitUntil(t, "keepAwake to hold sleep assertions", func() bool {
		return hasSleepAssertion(t, "PreventUserIdleSystemSleep", marker) &&
			hasSleepAssertion(t, "PreventSystemSleep", marker)
	})

	stop()
	waitUntil(t, "keepAwake to release sleep assertions after stop", func() bool {
		return !hasSleepAssertion(t, "PreventUserIdleSystemSleep", marker) &&
			!hasSleepAssertion(t, "PreventSystemSleep", marker)
	})
}

type awakeProbeProvider struct {
	t            *testing.T
	sawAssertion bool
}

func (p *awakeProbeProvider) run(ctx context.Context, a *AgentRun, jit string, out io.Writer) error {
	marker := "Created for PID: " + strconv.Itoa(os.Getpid()) + "."
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		b, err := testrun.Command(p.t, "/usr/bin/pmset", "-g", "assertions").CombinedOutput()
		if err == nil && strings.Contains(string(b), "PreventUserIdleSystemSleep") && strings.Contains(string(b), marker) {
			p.sawAssertion = true
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	return nil
}
func (*awakeProbeProvider) clean(context.Context, *AgentRun) error { return nil }
func (*awakeProbeProvider) launch(*AgentRun) runnerLaunch          { return runnerLaunch{} }
func (*awakeProbeProvider) ready() string                          { return "ok" }

// Intent (README, "Macs"): agentRunPlace holds a macOS idle-sleep assertion for
// the duration of a place's run and releases it before returning.
func TestAgentRunPlaceHoldsAndReleasesKeepAwake(t *testing.T) {
	if _, err := os.Stat(keepAwakeProgram); err != nil {
		t.Skip("no caffeinate")
	}
	marker := "Created for PID: " + strconv.Itoa(os.Getpid()) + "."
	p := &awakeProbeProvider{t: t}
	a := &AgentRun{Provider: "container", Place: "awake-test", Cores: 1, MemoryMB: 1024, StateDir: t.TempDir()}
	pr, pw := io.Pipe()
	go func() {
		io.WriteString(pw, "fake-jit\n")
	}()
	defer pw.Close()
	var out bytes.Buffer
	if code := agentRunPlace(a, p, pr, &out); code != ExitDone {
		t.Fatalf("agentRunPlace exited %d:\n%s", code, out.String())
	}
	if !p.sawAssertion {
		t.Fatalf("agentRunPlace did not hold PreventUserIdleSystemSleep while running place")
	}
	waitUntil(t, "agentRunPlace to release sleep assertion after returning", func() bool {
		return !hasSleepAssertion(t, "PreventUserIdleSystemSleep", marker)
	})
}

// Intent: when caffeinate is absent, keepAwake degrades to a no-op rather than
// failing a place's start.
func TestKeepAwakeMissingProgramIsNoOp(t *testing.T) {
	old := keepAwakeProgram
	keepAwakeProgram = "/nonexistent/caffeinate"
	t.Cleanup(func() { keepAwakeProgram = old })
	stop := keepAwake()
	stop()
}

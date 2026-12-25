// Package agent runs on each machine: it makes a place's container, virtual
// machine or host folder, runs one job in it and removes it.
package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/kunchenguid/runner-up/internal/cli"
	"github.com/kunchenguid/runner-up/internal/config"
	"github.com/kunchenguid/runner-up/internal/lock"
	"github.com/kunchenguid/runner-up/internal/version"
)

// The agent is this same program on each machine, run by the coordinator
// over SSH (or directly on the coordinator's own machine) as
// `runner-up agent run`. It reads the runner's one-time registration from its
// first line of input, makes a fresh place with its provider, runs the runner
// there for one job and removes the place whatever happened. Its input stays
// open while the coordinator's place runner wants the runner; the place
// runner stops it with the line "stop". Input that ends without it, or a
// hangup - the SSH connection dropped - leaves the place and its job running
// for the place runner to reconnect with `agent attach` (reconnect.go).
// Before making a place it removes anything left of the same place by an
// agent that was killed outright.

// provider makes a machine's places.
type provider interface {
	// run makes a fresh place, starts the runner in it with registration jit,
	// writes the runner's output to out and returns once the runner has ended
	// or ctx is done. The caller cleans up after it.
	run(ctx context.Context, a *AgentRun, jit string, out io.Writer) error
	// clean removes everything left of the place, running or not.
	clean(ctx context.Context, a *AgentRun) error
	// launch is what the place's runner gets besides its registration: the
	// fork guard unless forks are allowed, and the place's size (launch.go).
	launch(a *AgentRun) runnerLaunch
	// ready says "ok" when this machine can make the provider's places, or
	// why not. `agent probe` reports it for `machine add`.
	ready() string
}

type AgentRun struct {
	Provider string
	Place    string
	Cores    int
	MemoryMB int
	DiskGB   int
	Image    string
	// Switch is the Hyper-V switch a Hyper-V place joins.
	Switch string
	// Guest is the system a Hyper-V place's image runs: config.GuestLinux
	// or config.GuestWindows.
	Guest string
	// Network is the Docker network a Docker place's container joins, or
	// empty for Docker's default bridge.
	Network string
	// TartNetwork opts into the agent's public IPv4 stack for Tart jobs.
	TartNetwork string
	// ToolCache is the runner's tool cache for a host or tart place.
	ToolCache   string
	BootTimeout time.Duration
	// GuestCheck is how often a tart place reads its clone's boot session.
	GuestCheck time.Duration
	AllowForks bool
	// StateDir is the agent's own folder on its machine.
	StateDir string
	// Self is this program, which a place runs as its fork guard.
	Self string
}

func (a *AgentRun) Dir() string { return filepath.Join(a.StateDir, "places", a.Place) }

// SizeEnv lets jobs on uncapped host places keep their workers within their
// reservation, and tells jobs in containers and VMs the same configured size.
func (a *AgentRun) SizeEnv() []string {
	return []string{"RUNNER_UP_CORES=" + strconv.Itoa(a.Cores), "RUNNER_UP_MEMORY_MB=" + strconv.Itoa(a.MemoryMB)}
}

func providerFor(name string) (provider, error) {
	switch name {
	case config.ProviderDocker:
		return dockerProvider{}, nil
	case config.ProviderKVM:
		return kvmProvider{}, nil
	case config.ProviderTart:
		return tartProvider{}, nil
	case config.ProviderHost:
		return hostProvider{}, nil
	case config.ProviderAccount:
		return accountProvider{}, nil
	case config.ProviderHyperV:
		return hypervProvider{}, nil
	case config.ProviderContainer:
		return appleContainerProvider{}, nil
	}
	return nil, fmt.Errorf("unknown provider %q", name)
}

// AgentCommands are the agent's commands, the ones AgentMain takes.
var AgentCommands = []string{"probe", "vms", "memory", "disk", "vm-disks", "check", "record-check", "run", "clean", "attach", "measure", "service-version", "update-service"}

// AgentMain is `runner-up agent`.
func AgentMain(args []string) int {
	usage := "usage: runner-up agent " + strings.Join(AgentCommands, "|")
	switch {
	case cli.Help(args):
		fmt.Println(usage)
		return 0
	case len(args) == 0:
		fmt.Fprintln(os.Stderr, usage)
		return 2
	case !slices.Contains(AgentCommands, args[0]):
		fmt.Fprintln(os.Stderr, "unknown agent command", args[0])
		fmt.Fprintln(os.Stderr, usage)
		return 2
	}
	// Only run, attach, clean, measure and record-check take more than their
	// name.
	switch args[0] {
	case "service-version", "update-service", "probe", "vms", "memory", "disk", "vm-disks", "check":
		fs := flag.NewFlagSet("agent "+args[0], flag.ContinueOnError)
		if code, stop := cli.Parse(fs, args[1:], false); stop {
			return code
		}
	}
	switch args[0] {
	case "service-version":
		// The version of runner-up's Windows service here.
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		v, err := serviceVersion(ctx)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return ExitFailed
		}
		fmt.Println(v)
		return 0
	case "update-service":
		// Hand runner-up's Windows service here a signed release.
		return updateServiceMain(os.Stdin, os.Stdout, updateService)
	case "measure":
		return MeasureMain(args[1:])
	case "record-check":
		return recordCheckMain(args[1:])
	case "probe":
		b, _ := json.MarshalIndent(probe(), "", "  ")
		fmt.Println(string(b))
		return 0
	case "vms":
		// The macOS virtual machines running here, for the coordinator's
		// count against the framework's limit.
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		vms, err := runningMacVMs(ctx)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return ExitFailed
		}
		b, _ := json.Marshal(vms)
		fmt.Println(string(b))
		return 0
	case "memory":
		// The memory free here and what the places running here use, for
		// the coordinator's check against the machine's free-memory floor.
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		m, err := readMemory(ctx, filepath.Join(config.DefaultStateDir(), "agent"))
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return ExitFailed
		}
		b, _ := json.Marshal(m)
		fmt.Println(string(b))
		return 0
	case "disk":
		// The disk free here, for the coordinator's placement headroom
		// and stop line (README.md, "Free-disk floor").
		d, err := readDisk(diskFolders(filepath.Join(config.DefaultStateDir(), "agent")), volumeFreeBytes)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return ExitFailed
		}
		b, _ := json.Marshal(d)
		fmt.Println(string(b))
		return 0
	case "vm-disks":
		// What the virtual machine of each place here has written. Apart from
		// disk, which is read every few seconds: a Mac takes seconds to add
		// this up for a disk of 90 GB.
		files, err := vmDiskFiles(filepath.Join(config.DefaultStateDir(), "agent"))
		var disks map[string]VMDisk
		if err == nil {
			disks, err = readVMDisks(files, writtenBytes, volumeFreeBytes)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return ExitFailed
		}
		b, _ := json.Marshal(disks)
		fmt.Println(string(b))
		return 0
	case "check":
		// The machine's latest check result, for the coordinator.
		c, err := readCheck(checkPath(), time.Now())
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return ExitFailed
		}
		b, _ := json.Marshal(c)
		fmt.Println(string(b))
		return 0
	}
	fs := flag.NewFlagSet("agent "+args[0], flag.ContinueOnError)
	a := &AgentRun{}
	fs.StringVar(&a.Provider, "provider", "", "docker, kvm, tart, host, account, hyperv or container")
	fs.StringVar(&a.Place, "place", "", "the place's id")
	fs.IntVar(&a.Cores, "cores", 2, "cores the place gets")
	fs.IntVar(&a.MemoryMB, "memory", 4096, "memory the place gets, in MB")
	fs.IntVar(&a.DiskGB, "disk-gb", 0, "a KVM place's disk size, 40 GB by default, or the size a tart clone or Hyper-V disk grows to")
	fs.StringVar(&a.Image, "image", "", "the runner image, a KVM or Hyper-V place's base disk image, the tart image a tart place clones, or the image an Apple container place starts from")
	fs.StringVar(&a.Switch, "switch", config.DefaultSwitch, "the Hyper-V switch a Hyper-V place joins")
	fs.StringVar(&a.Guest, "guest", config.GuestLinux, "the system a Hyper-V place's image runs: linux or windows")
	fs.StringVar(&a.Network, "network", "", "the Docker network a Docker place's container joins; Docker's default bridge when empty")
	fs.StringVar(&a.TartNetwork, "tart-network", "", "experimental Tart network mode: isolated, or empty for default NAT")
	fs.StringVar(&a.ToolCache, "tool-cache", "", "the runner's tool cache: a host place's, kept between jobs (in the place's folder by default), or a folder inside a tart clone")
	boot := fs.Int("boot-timeout", 300, "seconds a KVM, tart or Hyper-V place may take to boot")
	guestCheck := fs.Int("guest-check", 30, "seconds between readings of a tart clone's boot session")
	fs.BoolVar(&a.AllowForks, "allow-forks", false, "run jobs from other repositories' pull requests")
	fs.StringVar(&a.StateDir, "state-dir", "", "the agent's folder; ~/.local/state/runner-up/agent by default, or %LOCALAPPDATA%\\runner-up\\agent on Windows")
	if code, stop := cli.Parse(fs, args[1:], false); stop {
		return code
	}
	a.BootTimeout = time.Duration(*boot) * time.Second
	a.GuestCheck = time.Duration(max(*guestCheck, 1)) * time.Second
	if a.StateDir == "" {
		a.StateDir = filepath.Join(config.DefaultStateDir(), "agent")
	}
	if a.Place == "" || strings.ContainsAny(a.Place, "/ \t\n") {
		fmt.Fprintln(os.Stderr, "a plain --place is needed")
		return 2
	}
	if err := config.ValidateTartNetwork(a.Provider, a.TartNetwork); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	if args[0] == "attach" {
		return agentAttach(a, os.Stdin, os.Stdout)
	}
	p, err := providerFor(a.Provider)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	if a.Self, err = os.Executable(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return ExitFailed
	}
	if args[0] == "clean" {
		return agentClean(a, p)
	}
	return agentRunPlace(a, p, os.Stdin, os.Stdout)
}

// agentRunPlace is `agent run`.
func agentRunPlace(a *AgentRun, p provider, in io.Reader, stdout io.Writer) int {
	// Once the SSH connection is gone, writing output fails; the agent must
	// carry on and clean up rather than die of the broken pipe.
	signal.Ignore(syscall.SIGPIPE)
	r := bufio.NewReader(in)
	jit, err := r.ReadString('\n')
	jit = strings.TrimSpace(jit)
	if jit == "" {
		fmt.Fprintf(stdout, "runner-up agent: no runner registration on input (%v)\n", err)
		return ExitFailed
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := newSession(cancel)
	say := s.say
	first := s.attach(&quietWriter{w: stdout}, nil)
	go s.readLink(first, r)
	// A stop signal ends the run on purpose; a hangup is a lost link.
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	defer signal.Stop(signals)
	go func() {
		for {
			select {
			case sig := <-signals:
				if sig == syscall.SIGHUP {
					s.lose(first)
				} else {
					s.stop()
				}
			case <-ctx.Done():
				return
			}
		}
	}()

	unlock, err := LockPlace(ctx, a)
	if err != nil {
		say("%v", err)
		return ExitFailed
	}
	defer unlock()
	if closeLinks, err := s.listen(a); err != nil {
		say("cannot take a reconnect, so a lost connection stops place %s: %v", a.Place, err)
		s.noReconnect()
	} else {
		defer closeLinks()
	}
	cleanUp := func() {
		c, done := context.WithTimeout(context.Background(), 2*time.Minute)
		defer done()
		if err := p.clean(c, a); err != nil {
			say("could not clean up place %s: %v", a.Place, err)
		}
	}
	cleanUp()
	say("making place %s with %s (%d cores, %d MB)", a.Place, a.Provider, a.Cores, a.MemoryMB)
	code := ExitDone
	if err := p.run(ctx, a, jit, s); err != nil {
		say("place %s failed: %v", a.Place, err)
		code = ExitFailed
	} else if ctx.Err() != nil {
		say("place %s stopped", a.Place)
	} else {
		say("place %s finished", a.Place)
	}
	cleanUp()
	s.finish(code)
	return code
}

func agentClean(a *AgentRun, p provider) int {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	unlock, err := LockPlace(ctx, a)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return ExitFailed
	}
	defer unlock()
	if err := p.clean(ctx, a); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return ExitFailed
	}
	return ExitDone
}

// LockPlace keeps two agents out of one place: a new run waits for an earlier
// agent still cleaning up, for up to two minutes. Its release deletes the
// lock file and the place's folder, if nothing else is left in it, so a
// finished place leaves nothing behind. The file is deleted while still
// locked, so an agent that opened it before then and locks it after finds it
// is no longer the place's lock file and tries again.
func LockPlace(ctx context.Context, a *AgentRun) (func(), error) {
	path := filepath.Join(a.Dir(), "agent.lock")
	deadline := time.Now().Add(2 * time.Minute)
	asked := false
	for {
		if err := os.MkdirAll(a.Dir(), 0o700); err != nil {
			return nil, err
		}
		f, err := lock.Busy(path)
		if errors.Is(err, os.ErrNotExist) {
			// The holder before deleted the folder in between.
			continue
		}
		if err != nil {
			return nil, err
		}
		if f != nil && isFileAt(f, path) {
			return func() {
				os.Remove(path)
				f.Close()
				os.Remove(a.Dir())
			}, nil
		}
		if f != nil {
			// The holder before deleted it: lock the file now at path.
			f.Close()
			continue
		}
		if !asked {
			// The holder may be a run that lost its link and waits for a
			// reconnect that will not come, since the place is wanted again.
			askToLetGo(a)
			asked = true
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("place %s is still held by another agent", a.Place)
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("stopped while waiting for place %s", a.Place)
		case <-time.After(time.Second):
		}
	}
}

// isFileAt says whether the open file f is the one now at path.
func isFileAt(f *os.File, path string) bool {
	held, err1 := f.Stat()
	now, err2 := os.Stat(path)
	return err1 == nil && err2 == nil && os.SameFile(held, now)
}

// quietWriter drops write errors: output is for the coordinator's log, and a
// lost connection must not stop the clean-up.
type quietWriter struct{ w io.Writer }

func (q *quietWriter) Write(b []byte) (int, error) {
	q.w.Write(b)
	return len(b), nil
}

// waitOrStop waits for cmd. When ctx is done first, it calls stop, then kills
// the process if it has not ended within grace.
func waitOrStop(ctx context.Context, cmd *exec.Cmd, stop func(), grace time.Duration) error {
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
	}
	if stop != nil {
		stop()
	}
	select {
	case err := <-done:
		return err
	case <-time.After(grace):
		cmd.Process.Kill()
		return <-done
	}
}

// Probe is what `agent probe` reports about its machine, for `machine add`:
// for each provider, "ok" when it can run here, or why not.
type Probe struct {
	Version  string `json:"version"`
	OS       string `json:"os"`
	Arch     string `json:"arch"`
	Cores    int    `json:"cores"`
	MemoryMB int    `json:"memoryMB"`
	Docker   string `json:"docker"`
	KVM      string `json:"kvm"`
	Tart     string `json:"tart"`
	Host     string `json:"host"`
	// Account and HyperV are for Windows machines.
	Account string `json:"account,omitempty"`
	HyperV  string `json:"hyperv,omitempty"`
	// Container is empty from an agent older than its reading.
	Container string `json:"container,omitempty"`
}

// reading is where p keeps provider's answer.
func (p *Probe) reading(provider string) *string {
	switch provider {
	case config.ProviderDocker:
		return &p.Docker
	case config.ProviderKVM:
		return &p.KVM
	case config.ProviderTart:
		return &p.Tart
	case config.ProviderHost:
		return &p.Host
	case config.ProviderAccount:
		return &p.Account
	case config.ProviderHyperV:
		return &p.HyperV
	case config.ProviderContainer:
		return &p.Container
	}
	return nil
}

// Ready is p's answer for provider: "ok", why not, or empty when the agent
// gave none.
func (p Probe) Ready(provider string) string {
	if r := p.reading(provider); r != nil {
		return *r
	}
	return ""
}

// probe reads the machine. A Windows machine answers only for its own
// providers, and other machines leave those out.
func probe() Probe {
	p := Probe{Version: version.Version, OS: runtime.GOOS, Arch: runtime.GOARCH, Cores: runtime.NumCPU(), MemoryMB: memoryMB()}
	windows := runtime.GOOS == "windows"
	for _, name := range config.Providers {
		pr, _ := providerFor(name)
		switch {
		case slices.Contains(config.WindowsProviders, name) == windows:
			*p.reading(name) = pr.ready()
		case windows:
			*p.reading(name) = "Windows machines run account and hyperv places"
		}
	}
	return p
}

func (dockerProvider) ready() string {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if out, err := exec.CommandContext(ctx, "docker", "info", "--format", "{{.ServerVersion}}").CombinedOutput(); err != nil {
		return FirstLine(string(out), err)
	}
	return "ok"
}

func (kvmProvider) ready() string            { return kvmReady() }
func (tartProvider) ready() string           { return tartReady() }
func (hostProvider) ready() string           { return hostReady() }
func (accountProvider) ready() string        { return accountReady() }
func (hypervProvider) ready() string         { return hypervReady() }
func (appleContainerProvider) ready() string { return containerReady() }

func FirstLine(out string, err error) string {
	line, _, _ := strings.Cut(strings.TrimSpace(out), "\n")
	if line == "" && err != nil {
		line = err.Error()
	}
	return line
}

// ensureDir makes dir and returns it.
func ensureDir(dir string) (string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	return dir, nil
}

func ExitCode(err error) int {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	if err != nil {
		return -1
	}
	return 0
}

// Exit codes of run-place and agent run.
const (
	ExitDone      = 0
	ExitFailed    = 1
	ExitUnstarted = 3
	// ExitGone: agent attach found no run holding the place.
	ExitGone = 4
)

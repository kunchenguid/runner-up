package agent

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/kunchenguid/runner-up/internal/cli"
	"github.com/kunchenguid/runner-up/internal/config"
)

// A machine's own check is a program its owner writes and its timer runs
// (`agent record-check`). The latest result is kept here, on the machine, so
// the coordinator reads it (`agent check`) without waiting for the check: a
// check may take far longer than a placement pass may wait.

// CheckResult is one run of the machine's check, as it is kept.
type CheckResult struct {
	// At is when the run started, so a result never looks newer than what
	// it saw.
	At   time.Time `json:"at"`
	Pass bool      `json:"pass"`
	// Pools, when the check named any, are the only pools the machine takes
	// while the result holds: nil is every pool, empty is none.
	Pools  []string `json:"pools"`
	Reason string   `json:"reason,omitempty"`
}

// Check is the latest result as `agent check` answers it.
type Check struct {
	// Recorded is false until a check has recorded a result here.
	Recorded bool `json:"recorded"`
	// AgeSeconds is the result's age by this machine's own clock, so the
	// coordinator's clock never enters into it.
	AgeSeconds int      `json:"ageSeconds"`
	Pass       bool     `json:"pass"`
	Pools      []string `json:"pools"`
	Reason     string   `json:"reason,omitempty"`
}

const (
	checkTimeout = time.Minute
	// checkOutputMax bounds what is kept of a check's output.
	checkOutputMax = 64 << 10
	checkReasonMax = 200
)

func checkPath() string { return filepath.Join(config.DefaultStateDir(), "agent", "check.json") }

func readCheck(path string, now time.Time) (Check, error) {
	var r CheckResult
	err := config.ReadJSON(path, &r)
	if errors.Is(err, fs.ErrNotExist) {
		return Check{}, nil
	}
	if err != nil {
		return Check{}, fmt.Errorf("unreadable check result: %w", err)
	}
	age := now.Sub(r.At)
	// A clock set back would otherwise keep an old result fresh.
	if age < -time.Minute {
		return Check{}, errors.New("the check result is dated in the future")
	}
	return Check{Recorded: true, AgeSeconds: max(int(age/time.Second), 0), Pass: r.Pass, Pools: r.Pools, Reason: r.Reason}, nil
}

// recordCheckMain is `agent record-check [--timeout D] -- PROGRAM [ARG...]`.
// It exits 0 once a result is recorded, pass or fail, so a timer unit does
// not count a failing check as a broken unit.
func recordCheckMain(args []string) int {
	fset := flag.NewFlagSet("agent record-check", flag.ContinueOnError)
	timeout := fset.Duration("timeout", checkTimeout, "how long the check may run before it counts as failed")
	// The program follows "--", so a stray word is never run as one.
	dash := slices.Index(args, "--")
	flags, program := args, []string(nil)
	if dash >= 0 {
		flags, program = args[:dash], args[dash+1:]
	}
	if code, stop := cli.Parse(fset, flags, true); stop {
		return code
	}
	if fset.NArg() > 0 || len(program) == 0 || *timeout <= 0 {
		if fset.NArg() > 0 {
			fmt.Fprintf(os.Stderr, "the check program follows --; got %s\n", strings.Join(fset.Args(), " "))
		}
		fmt.Fprintln(os.Stderr, "usage: runner-up agent record-check [--timeout 1m] -- PROGRAM [ARG...]")
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	r := runCheck(ctx, *timeout, program)
	// Stopped from outside, the check saw nothing: the last result stands
	// until it ages out.
	if ctx.Err() != nil {
		return ExitFailed
	}
	path := checkPath()
	err := os.MkdirAll(filepath.Dir(path), 0o700)
	if err == nil {
		err = config.WriteJSON(path, r)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return ExitFailed
	}
	verdict := "failed"
	if r.Pass {
		verdict = "passed"
	}
	if r.Pools != nil {
		verdict += ", pools: " + strings.Join(r.Pools, ",")
	}
	fmt.Printf("check %s: %s\n", verdict, r.Reason)
	return 0
}

// capped keeps the first checkOutputMax bytes written to it.
type capped struct{ kept bytes.Buffer }

func (c *capped) Write(p []byte) (int, error) {
	c.kept.Write(p[:min(len(p), checkOutputMax-c.kept.Len())])
	return len(p), nil
}

func (c *capped) String() string { return c.kept.String() }

// runCheck runs the check program. Exit 0 passes. A line "pools: a, b" of
// its output narrows the pools a passing machine takes, and the first other
// line is the reason.
func runCheck(ctx context.Context, timeout time.Duration, argv []string) CheckResult {
	r := CheckResult{At: time.Now().UTC()}
	run, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(run, argv[0], argv[1:]...)
	var stdout, stderr capped
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	// A hung tool the check started must neither outlive it nor hold its
	// output open.
	killGroup := killWholeGroup(cmd)
	cmd.WaitDelay = 2 * time.Second
	err := cmd.Run()
	killGroup()
	for _, line := range strings.Split(stdout.String(), "\n") {
		line = printable(line)
		if names, ok := strings.CutPrefix(line, "pools:"); ok {
			r.Pools = append([]string{}, strings.FieldsFunc(names, func(c rune) bool { return c == ',' || c == ' ' })...)
			slices.Sort(r.Pools)
			r.Pools = slices.Compact(r.Pools)
		} else if r.Reason == "" {
			r.Reason = plainLine(line)
		}
	}
	switch {
	case run.Err() != nil:
		r.Reason = "the check did not finish within " + timeout.String()
	// A check that exited 0 but left a child holding its output did finish.
	case err == nil || errors.Is(err, exec.ErrWaitDelay):
		r.Pass = true
	case r.Reason == "":
		first, _, _ := strings.Cut(strings.TrimSpace(stderr.String()), "\n")
		if r.Reason = plainLine(first); r.Reason == "" {
			r.Reason = plainLine(err.Error())
		}
	}
	return r
}

// printable is s as one line a terminal can show.
func printable(s string) string {
	return strings.TrimSpace(strings.Map(func(c rune) rune {
		if unicode.IsPrint(c) {
			return c
		}
		return ' '
	}, s))
}

// plainLine is printable s, at most checkReasonMax characters.
func plainLine(s string) string {
	s = printable(s)
	if r := []rune(s); len(r) > checkReasonMax {
		return string(r[:checkReasonMax])
	}
	return s
}

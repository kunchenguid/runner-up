//go:build !windows

package agent

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/kunchenguid/runner-up/internal/config"
	"github.com/kunchenguid/runner-up/internal/testrun"
)

// stoppableRunSH is a stand-in for GitHub's runner, shaped as it is where a
// stop matters. Like GitHub's run.sh, it has no handler for SIGTERM and runs
// the listener in the foreground. Like GitHub's Runner.Listener, the listener
// catches SIGTERM, then ends its job and tells GitHub before it exits, which
// here takes the seconds the test fills in and leaves the file told-github.
const stoppableRunSH = `#!/bin/bash
bash -c '
trap "sleep %v; : > told-github; exit 0" TERM
echo "Listening for Jobs"
while :; do sleep 0.05; done
'
`

// Intent (a bug seen on GitHub: jobs stopped on a host place ended on the
// machine within seconds, yet GitHub showed them running for about ten more
// minutes and then failed them for lost communication). A stopped host
// runner has hostStopGrace to tell GitHub its job ended: the agent waits for
// the runner's listener, not for run.sh, before it kills what is left of the
// runner's group.
func TestStoppedHostRunnerHasTimeToTellGitHubItsJobEnded(t *testing.T) {
	if _, err := exec.LookPath("tar"); err != nil {
		t.Skip("no tar")
	}
	work := t.TempDir()
	// Longer than the agent waits for the runner's output once run.sh has
	// ended, the most an agent that waited for run.sh gave the listener.
	tell := hostOutputWait + 2*time.Second
	archive := filepath.Join(work, "runner.tar.gz")
	if err := writeTarGz(archive, "run.sh", fmt.Sprintf(stoppableRunSH, tell.Seconds())); err != nil {
		t.Fatal(err)
	}
	had := runnerArchive
	runnerArchive = archive
	t.Cleanup(func() { runnerArchive = had })

	p := hostProvider{}
	a := &AgentRun{Provider: config.ProviderHost, Place: "mac-host", StateDir: filepath.Join(work, "state"),
		Self: "/usr/local/bin/runner-up"}
	t.Cleanup(func() {
		b, _ := os.ReadFile(p.pidFile(a))
		if pgid, _ := strconv.Atoi(strings.TrimSpace(string(b))); pgid > 1 {
			syscall.Kill(-pgid, syscall.SIGKILL)
		}
	})
	pr, pw := io.Pipe()
	listening := make(chan struct{})
	go func() {
		sc := bufio.NewScanner(pr)
		for sc.Scan() {
			if sc.Text() == "Listening for Jobs" {
				close(listening)
			}
		}
	}()
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	ended := make(chan error, 1)
	go func() { ended <- p.run(ctx, a, "stand-in-registration", pw); pw.Close() }()
	testrun.Receive(t, listening, "the runner to listen for jobs")

	stop()
	stopped := time.Now()
	if err := testrun.Receive(t, ended, "the stopped place to end"); err != nil {
		t.Fatal(err)
	}
	if !exists(filepath.Join(p.jobDir(a), "runner", "told-github")) {
		t.Fatalf("the runner's group was killed %s after the stop, before its listener told GitHub its job ended (it needs %s)",
			time.Since(stopped).Round(100*time.Millisecond), tell)
	}
}

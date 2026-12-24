//go:build darwin && arm64

package cmd

import (
	"bytes"
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/actions/scaleset"
	"github.com/kunchenguid/runner-up/internal/config"
	"github.com/kunchenguid/runner-up/internal/coordinator"
	"github.com/kunchenguid/runner-up/internal/testbin"
)

// diskTart is a stand-in tart whose machines are folders of $TART_HOME, as
// Tart's are, each with a disk of its own. Its guest is this computer running
// the stand-in runner, whatever script the agent hands it.
const diskTart = `#!/bin/bash
t=$TART_HOME/vms
mkdir -p "$t"
cmd=$1; shift
case $cmd in
list)
  sep=""; printf '['
  for v in "$t"/*/; do
    [ -d "$v" ] || continue
    r=false; [ -e "$v/running" ] && r=true
    printf '%s{"Name":"%s","Source":"local","Running":%s}' "$sep" "$(basename "$v")" "$r"; sep=,
  done
  printf ']\n';;
get) echo '{"OS":"darwin"}';;
clone) mkdir "$t/$2" && : > "$t/$2/disk.img";;
run)
  v=$t/${!#}
  echo $$ > "$v/running"
  trap 'rm -f "$v/running"; exit 0' TERM INT
  while [ -e "$v/running" ]; do sleep 0.05; done;;
exec)
  if [ "$1" != -i ]; then [ -e "$t/$1/running" ]; exit; fi
  read -r ACTIONS_RUNNER_INPUT_JITCONFIG
  export ACTIONS_RUNNER_INPUT_JITCONFIG d=$E2E_DIR/docker name=$2
  exec "$d/run.sh";;
stop) rm -f "$t/${!#}/running";;
delete)
  if [ -e "$E2E_DIR/keep" ]; then rm "$E2E_DIR/keep"; echo "$1 is busy" >&2; exit 1; fi
  rm -r "$t/$1";;
esac
`

// lowDiskSSH is the stand-in ssh on a machine whose disk is nearly full for
// as long as box-2's machine keeps its disk: the agent's own answers, with
// only their free space replaced.
var lowDiskSSH = strings.Replace(fakeSSH, `exec sh -c "$last"`, `case "$last" in
*"'agent' 'disk'"*|*"'agent' 'vm-disks'"*)
  free=40960
  [ -e "$E2E_DIR/low" ] && [ -e "$TART_HOME/vms/runner-up-box-2" ] && free=2000
  out=$(sh -c "$last") || exit
  printf '%s\n' "$out" | sed "s/\"freeMB\":[0-9]*/\"freeMB\":$free/g"
  exit ;;
esac
exec sh -c "$last"`, 1)

// Intent (README, "Free-disk stop line"; a Mac's disk filled to its last byte
// while a job's virtual machine ran, since runner-up read free disk only
// before a start): the real coordinator reads a Mac whose places are all busy
// and, under its stop line, has the real agent stop and delete the virtual
// machine that wrote the most, leaves the other job running, and names the
// lost job in status, through a restart, until it runs again. When the agent
// cannot delete the disk as the place ends, the coordinator has it clean the
// place again rather than stop the other job for space already given up.
func TestStopLineStopsTheLargestVirtualMacLive(t *testing.T) {
	e := newE2E(t)
	home := filepath.Join(e.dir, "tart")
	e.env = append(e.env, "TART_HOME="+home)
	for name, body := range map[string]string{"tart": diskTart, "ssh": lowDiskSSH} {
		if err := os.WriteFile(filepath.Join(e.dir, "bin", name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// The stand-in guest unpacks no runner, so its archive holds none.
	archive := filepath.Join(testbin.Dir(t), "no-runner.tar.gz")
	if err := os.WriteFile(archive, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	m := &e.cfg.Machines[0]
	m.Agent = testbin.Build(t, "-X github.com/kunchenguid/runner-up/internal/agent.runnerArchive="+archive)
	m.Cores, m.MemoryMB, m.MinFreeDiskMB, m.StopBelowFreeDiskMB = 8, 16384, 14336, 5120
	first := m.Places[0]
	first.Provider, first.Image = config.ProviderTart, "ghcr.io/cirruslabs/macos-sequoia-base:latest"
	second := first
	second.ID = "box-2"
	m.Places = []config.Place{first, second}
	e.save()

	jobs := map[string]scaleset.JobMessageBase{}
	for _, job := range []scaleset.JobMessageBase{verifyJob(t), journeysJob(t)} {
		jobs[job.JobDisplayName] = job
		e.actions.send(scaleset.JobAvailable{JobMessageBase: jobMessage(job, scaleset.MessageTypeJobAvailable)})
	}
	e.serve()
	runs, pids := map[string]coordinator.PlaceRun{}, map[string]int{}
	for id, mb := range map[string]int{"box-1": 8, "box-2": 24} {
		e.eventually(id+"'s runner starts in its machine", func() bool { pids[id], _ = e.containerIn(id); return pids[id] > 0 })
		var run coordinator.PlaceRun
		read := func() bool {
			return config.ReadJSON(filepath.Join(e.cfg.PlaceDir(id), "place.json"), &run) == nil
		}
		read()
		e.startJobNamed(pids[id], run.JobName)
		e.eventually(id+"'s job starts", func() bool { return read() && run.Started })
		runs[id] = run
		wrote := make([]byte, mb<<20)
		rand.Read(wrote)
		if err := os.WriteFile(filepath.Join(home, "vms", "runner-up-"+id, "disk.img"), wrote, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	lost := runs["box-2"]
	started := func(runner string) scaleset.JobStarted {
		return scaleset.JobStarted{RunnerName: runner, JobMessageBase: jobMessage(jobs[lost.JobName], scaleset.MessageTypeJobStarted)}
	}
	e.actions.send(started(lost.RunnerName))
	e.eventually("the coordinator hears which run the job is in", func() bool {
		var run coordinator.PlaceRun
		return config.ReadJSON(filepath.Join(e.cfg.PlaceDir("box-2"), "place.json"), &run) == nil && run.WorkflowRunID > 0
	})
	e.passes(2)
	if !alive(pids["box-1"]) || !alive(pids["box-2"]) {
		t.Fatalf("a job was stopped with 40 GB free\n%s", e.logs())
	}

	for _, name := range []string{"keep", "low"} {
		if err := os.WriteFile(filepath.Join(e.dir, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	e.eventually("the largest machine is stopped and its job kept", func() bool { return len(e.saved().DiskStopped) > 0 })
	e.eventually("the stopped machine's disk is deleted at the second try", func() bool {
		_, err := os.Stat(filepath.Join(home, "vms", "runner-up-box-2"))
		return os.IsNotExist(err)
	})
	if !e.logged("could not be deleted when it stopped") {
		t.Fatalf("the first try to delete the disk did not fail\n%s", e.logs())
	}
	if alive(pids["box-2"]) || !alive(pids["box-1"]) {
		t.Fatalf("box-1's job runs: %v, box-2's: %v; want only box-1's", alive(pids["box-1"]), alive(pids["box-2"]))
	}
	again := fmt.Sprintf("free disk 2000 MB, under the stop line 5120 MB, and it had written 24 MB; run it again: gh run rerun %d --failed --repo octo-org/app",
		jobs[lost.JobName].WorkflowRunID)
	if out := e.status(); !strings.Contains(out, fmt.Sprintf("stopped for disk octo-org/app %q in box-2 at ", lost.JobName)) || !strings.Contains(out, again) {
		t.Fatalf("status does not say how to run the lost job again:\n%s", out)
	}
	if code := e.stop(); code != 0 {
		t.Fatalf("coordinator exit=%d\n%s", code, e.logs())
	}
	e.serve()
	e.passes(2)
	out := e.status()
	if !strings.Contains(out, again) {
		t.Fatalf("a restart forgot the lost job:\n%s", out)
	}
	t.Logf("$ runner-up status\n%s", out)
	e.actions.send(started("runner-up-box-2-rerun"))
	e.eventually("the job that runs again is no longer listed", func() bool { return len(e.saved().DiskStopped) == 0 })
	if !alive(pids["box-1"]) {
		t.Fatalf("box-1's job did not outlive the stop\n%s", e.logs())
	}
	logs, _ := os.ReadFile(filepath.Join(e.dir, "coordinator-1.log"))
	for _, l := range bytes.Split(logs, []byte("\n")) {
		if bytes.Contains(l, []byte("disk")) {
			t.Logf("%s", l)
		}
	}
	e.endJob(pids["box-1"])
	e.eventually("box-1's job ends", func() bool { return !e.heldBy("box-1").Runs() })
	if code := e.stop(); code != 0 {
		t.Fatalf("coordinator exit=%d\n%s", code, e.logs())
	}
}

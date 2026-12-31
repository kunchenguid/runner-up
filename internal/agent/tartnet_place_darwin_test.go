package agent

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// isolatedFakeTart is the stand-in tart whose run records what descriptor
// --net-fd named: its address family and type, as Tart's own check sees it.
func isolatedFakeTart() string {
	return strings.Replace(fakeTart, `  uuidgen > "$v/boot"`, `  uuidgen > "$v/boot"
  for a; do case $a in --net-fd=*) /usr/bin/python3 -c "import socket; s=socket.socket(fileno=${a#--net-fd=}); print(s.family.name, s.type.name); s.detach()" > "$v/netfd" 2>&1;; esac; done`, 1)
}

// Intent (README, "Tart network isolation"): an isolated Tart place boots
// the clone with stock Tart's --net-fd on a datagram socket the agent
// owns, runs the job to its end over that link, then stops and deletes
// the clone; the default place's tart run line is untouched elsewhere.
func TestTartPlaceIsolatedNetworkHandsTartADatagramSocket(t *testing.T) {
	m := newTartMac(t)
	os.WriteFile(filepath.Join(m.dir, "bin", "tart"), []byte(isolatedFakeTart()), 0o755)
	a := m.run("jit-mac-iso", "--provider", "tart", "--place", "mac-iso", "--image", sequoia, "--tart-network", "isolated",
		"--boot-timeout", "30", "--guest-check", "1")
	vm := m.vm(CloneName("mac-iso"))
	m.eventually("the runner starts in the clone", a, func() bool { return m.pid("runner.pid") > 0 })
	share := filepath.Join(m.state, "places", "mac-iso", "share")
	log := m.lines(filepath.Join("tart", "tart.log"))
	wantRun := "run --no-graphics --dir=runner-up:" + share + ":ro --net-fd=3 " + CloneName("mac-iso")
	if !contains(log, wantRun) {
		t.Errorf("tart ran %q, want %q among them", log, wantRun)
	}
	if b, _ := os.ReadFile(filepath.Join(vm, "netfd")); strings.TrimSpace(string(b)) != "AF_UNIX SOCK_DGRAM" {
		t.Errorf("tart's --net-fd descriptor is %q, want an AF_UNIX SOCK_DGRAM socket", b)
	}
	m.touch("go")
	m.eventually("the job starts", a, func() bool { return strings.Contains(a.output(), "Running job: build") })
	m.touch("done")
	if code := m.exit(a); code != ExitDone {
		t.Fatalf("the agent exited %d:\n%s", code, a.output())
	}
	if exists(vm) || exists(share) {
		t.Errorf("the clone or its folder outlived the job: %v %v", exists(vm), exists(share))
	}
	if !strings.Contains(a.output(), "runner-up agent: place mac-iso finished") || strings.Contains(a.output(), "isolated Tart network") {
		t.Errorf("the agent said:\n%s", a.output())
	}
}

// Intent (README): when the clone stops under an isolated place, the job
// fails and nothing restarts it on Tart's default NAT.
func TestTartPlaceIsolatedNetworkFailsTheJobWhenTheCloneStops(t *testing.T) {
	m := newTartMac(t)
	os.WriteFile(filepath.Join(m.dir, "bin", "tart"), []byte(isolatedFakeTart()), 0o755)
	a := m.run("jit-mac-iso2", "--provider", "tart", "--place", "mac-iso2", "--image", sequoia, "--tart-network", "isolated",
		"--boot-timeout", "30", "--guest-check", "1")
	vm := m.vm(CloneName("mac-iso2"))
	m.eventually("the runner starts in the clone", a, func() bool { return m.pid("runner.pid") > 0 })
	m.touch("go")
	m.eventually("the job starts", a, func() bool { return strings.Contains(a.output(), "Running job: build") })
	b, _ := os.ReadFile(filepath.Join(vm, "running"))
	pid := 0
	for _, c := range strings.TrimSpace(string(b)) {
		pid = pid*10 + int(c-'0')
	}
	if pid <= 1 {
		t.Fatalf("the clone's tart run is %q", b)
	}
	// The VM dies: its tart run ends and its end of the link closes.
	syscall.Kill(pid, syscall.SIGKILL)
	os.Remove(filepath.Join(vm, "running"))
	if code := m.exit(a); code != ExitFailed {
		t.Fatalf("the agent exited %d, want %d:\n%s", code, ExitFailed, a.output())
	}
	if m.tartRuns("run ") != 1 {
		t.Errorf("tart run was started %d times; the job must not be retried on NAT", m.tartRuns("run "))
	}
	if exists(vm) {
		t.Error("the stopped clone was not deleted")
	}
	t.Logf("agent output:\n%s", a.output())
}

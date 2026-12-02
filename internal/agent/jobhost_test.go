package agent

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"

	"github.com/kunchenguid/runner-up/internal/config"
	"github.com/kunchenguid/runner-up/internal/testrun"
	"github.com/kunchenguid/runner-up/internal/version"
)

// Intent (README, "What you need" and "Windows machines"): each Windows job of
// an account place runs as a brand-new standard account that is deleted after
// it, whatever happened - passed, failed, stopped, or cut off by a restart; the
// service never deletes an account it did not record; a place whose cleanup
// failed takes no job until a later sweep succeeds; the runner's one-time
// registration reaches the job only on its input, never in a file or a
// program's arguments; and the job ends when the agent's end of the pipe
// closes.

// fakeHost stands in for Windows: accounts by name, and a log of every call.
type fakeHost struct {
	mu       sync.Mutex
	accounts map[string]string // name -> SID
	calls    []string
	files    map[string]map[string][]byte
	input    []byte
	share    config.Share
	fail     map[string]int // step -> failures left
	jobs     []*fakeJob
	nextSID  int
	output   string
	exit     int
	block    bool
	// lostSID makes CreateAccount make the account and then fail to read
	// its SID.
	lostSID bool
}

func newFakeHost() *fakeHost {
	return &fakeHost{accounts: map[string]string{}, files: map[string]map[string][]byte{}, fail: map[string]int{},
		output: "√ Connected to GitHub\nCurrent runner version: '" + runnerVersion + "'\nRunning job: build\n"}
}

func (h *fakeHost) call(step string, a Account) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls = append(h.calls, step+" "+a.Name)
	if h.fail[step] > 0 {
		h.fail[step]--
		return fmt.Errorf("%s failed", step)
	}
	return nil
}

func (h *fakeHost) LookupAccount(name string) (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.accounts[name], nil
}

func (h *fakeHost) CreateAccount(name string, password []uint16) (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls = append(h.calls, "create "+name)
	if _, ok := h.accounts[name]; ok {
		return "", errAccountExists
	}
	h.nextSID++
	sid := fmt.Sprintf("S-1-5-21-1-2-3-%d", 1000+h.nextSID)
	h.accounts[name] = sid
	if h.lostSID {
		return "", errors.New("made, but not found")
	}
	return sid, nil
}

func (h *fakeHost) Prepare(a Account, files map[string][]byte) error {
	h.mu.Lock()
	h.files[a.Name] = files
	h.mu.Unlock()
	return h.call("prepare", a)
}

func (h *fakeHost) Start(a Account, password []uint16, input []byte, share config.Share) (Running, error) {
	if err := h.call("start", a); err != nil {
		return nil, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.input = append([]byte(nil), input...)
	h.share = share
	j := &fakeJob{out: strings.NewReader(h.output), exit: h.exit, stopped: make(chan struct{}), block: h.block, host: h, name: a.Name}
	h.jobs = append(h.jobs, j)
	return j, nil
}

func (h *fakeHost) DisableAccount(a Account) error    { return h.call("disable-account", a) }
func (h *fakeHost) EndProcesses(a Account) error      { return h.call("end-processes", a) }
func (h *fakeHost) RemoveTasks(a Account) error       { return h.call("remove-tasks", a) }
func (h *fakeHost) RemoveSharedFiles(a Account) error { return h.call("remove-shared-files", a) }
func (h *fakeHost) DeleteProfile(a Account) error     { return h.call("delete-profile", a) }
func (h *fakeHost) RemoveFolder(a Account) error      { return h.call("remove-folder", a) }
func (h *fakeHost) DeleteAccount(a Account) error {
	if err := h.call("delete-account", a); err != nil {
		return err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.accounts[a.Name] == a.SID {
		delete(h.accounts, a.Name)
	}
	return nil
}
func (h *fakeHost) Verify(a Account) error {
	if err := h.call("verify", a); err != nil {
		return err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.accounts[a.Name] == a.SID {
		return errors.New("the account is still there")
	}
	return nil
}

func (h *fakeHost) steps() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.calls...)
}

func (h *fakeHost) started() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.jobs)
}

type fakeJob struct {
	out     io.Reader
	exit    int
	block   bool
	stopped chan struct{}
	once    sync.Once
	host    *fakeHost
	name    string
}

func (j *fakeJob) Output() io.Reader { return j.out }
func (j *fakeJob) Wait() (int, error) {
	if j.block {
		<-j.stopped
		return 1, nil
	}
	return j.exit, nil
}
func (j *fakeJob) Stop() {
	j.once.Do(func() {
		j.host.mu.Lock()
		j.host.calls = append(j.host.calls, "stop "+j.name)
		j.host.mu.Unlock()
		close(j.stopped)
	})
}
func (j *fakeJob) Close() {
	j.host.mu.Lock()
	j.host.calls = append(j.host.calls, "close "+j.name)
	j.host.mu.Unlock()
}

// A registration as GitHub's runner scale sets hand one out: base64 JSON.
const registration = "eyJydW5uZXIiOiJ7XCJBZ2VudElkXCI6MTIzfSIsIi5jcmVkZW50aWFscyI6InsuLi59In0="

func runRequest(place string) JobRequest {
	return JobRequest{Version: jobRequestVersion, Op: "run", Place: place, Cores: 2, MemoryMB: 4096, Registration: registration}
}

// serve sends req as the agent does, holding its end open until the service
// has answered, and returns what the service wrote.
func askJobHost(t *testing.T, s *Server, req JobRequest) (string, error) {
	t.Helper()
	b, err := req.encode()
	if err != nil {
		t.Fatal(err)
	}
	in, w := io.Pipe()
	go w.Write(b)
	var out bytes.Buffer
	err = s.Serve(context.Background(), in, &out)
	w.Close()
	return out.String(), err
}

func testFiles(req JobRequest) (map[string][]byte, error) {
	return accountJobFiles(`C:\runner-up\cache\`+runnerZipName("x64"), runnerWindowsSHA256["x64"],
		`C:\Program Files\runner-up\runner-up.exe`, req), nil
}

func newTestServer(t *testing.T, h *fakeHost) *Server {
	t.Helper()
	return NewServer(Options{Records: filepath.Join(t.TempDir(), "job-accounts.json"), Files: testFiles, CleanWait: time.Second}, h,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
}

var cleanupOrder = []string{"disable-account", "remove-tasks", "end-processes", "remove-shared-files", "delete-profile", "remove-folder", "delete-account", "verify"}

func stepsOf(calls []string, name string) []string {
	var out []string
	for _, c := range calls {
		if step, n, _ := strings.Cut(c, " "); n == name {
			out = append(out, step)
		}
	}
	return out
}

// waitStarted waits until n jobs have started on h.
func waitStarted(t *testing.T, h *fakeHost, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for h.started() < n {
		if time.Now().After(deadline) {
			t.Fatalf("%d of %d jobs started", h.started(), n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestEachJobRunsAsAFreshAccountDeletedAfterwards(t *testing.T) {
	h := newFakeHost()
	s := newTestServer(t, h)
	var out string
	for i := 0; i < 2; i++ {
		o, err := askJobHost(t, s, runRequest("win-pc-1"))
		if err != nil {
			t.Fatalf("job %d: %v\n%s", i, err, o)
		}
		out += o
	}
	var names []string
	for _, c := range h.steps() {
		if strings.HasPrefix(c, "create ") {
			names = append(names, strings.TrimPrefix(c, "create "))
		}
	}
	if len(names) != 2 || names[0] == names[1] {
		t.Fatalf("two jobs made accounts %q, want two different ones", names)
	}
	for _, n := range names {
		if !regexp.MustCompile(`^rujob-[0-9a-f]{8}$`).MatchString(n) || len(n) > 20 {
			t.Errorf("account %q is not rujob-<8 hex> within Windows' 20 characters", n)
		}
		// The job object is ended even after a clean exit, so nothing the
		// job started outlives it.
		want := append([]string{"create", "prepare", "start", "stop", "close"}, cleanupOrder...)
		if got := stepsOf(h.steps(), n); strings.Join(got, " ") != strings.Join(want, " ") {
			t.Errorf("%s went through %q, want %q", n, got, want)
		}
	}
	if len(h.accounts) != 0 {
		t.Errorf("accounts left after the jobs: %v", h.accounts)
	}
	if as, _ := s.load(); len(as) != 0 {
		t.Errorf("records left after the jobs: %v", as)
	}
	// This test owns the service's running as and start script lines.
	if !strings.Contains(out, "runner-up service: running as rujob-") || !strings.Contains(out, "Running job: build") ||
		!strings.Contains(out, "runner-up service: start script ended with 0") {
		t.Errorf("the job's output and end did not reach the agent:\n%s", out)
	}
	if h.share != (config.Share{Cores: 2, MemoryMB: 4096}) {
		t.Errorf("the job was contained to %+v, want the request's 2 cores and 4096 MB", h.share)
	}
}

func TestRegistrationReachesTheJobOnlyOnItsInput(t *testing.T) {
	h := newFakeHost()
	s := newTestServer(t, h)
	if _, err := askJobHost(t, s, runRequest("win-pc-2")); err != nil {
		t.Fatal(err)
	}
	if string(h.input) != registration+"\n" {
		t.Fatalf("the start script's input is %q, want the registration alone", h.input)
	}
	for name, files := range h.files {
		for f, b := range files {
			if bytes.Contains(b, []byte(registration)) {
				t.Errorf("%s's %s holds the registration", name, f)
			}
		}
		if len(files[startFile]) == 0 || len(files[guardFile]) == 0 {
			t.Errorf("%s's folder lacks the start script or the guard: %v", name, files)
		}
	}
	line := jobCommandLine(`C:\Windows\System32\WindowsPowerShell\v1.0\powershell.exe`, `C:\runner-up\jobs\rujob-a1b2c3d4`)
	if want := `"C:\Windows\System32\WindowsPowerShell\v1.0\powershell.exe" -NoLogo -NoProfile -NonInteractive -ExecutionPolicy Bypass -File "C:\runner-up\jobs\rujob-a1b2c3d4\start.ps1"`; line != want {
		t.Errorf("the start script's command line is %s, want %s", line, want)
	}
}

func TestRequestsThatCouldReachAScriptAreRefused(t *testing.T) {
	h := newFakeHost()
	s := newTestServer(t, h)
	for _, tc := range []struct {
		why string
		req JobRequest
	}{
		{"a registration that is not base64", JobRequest{Version: jobRequestVersion, Op: "run", Place: "win-pc-1", Cores: 2, MemoryMB: 4096, Registration: "abc\"; Remove-Item C:\\ -Recurse"}},
		{"a place that is a path", JobRequest{Version: jobRequestVersion, Op: "run", Place: `..\..\Windows`, Cores: 2, MemoryMB: 4096, Registration: registration}},
		{"another version", JobRequest{Version: "runner-up/0", Op: "run", Place: "win-pc-1", Cores: 2, MemoryMB: 4096, Registration: registration}},
		{"no share", JobRequest{Version: jobRequestVersion, Op: "run", Place: "win-pc-1", Registration: registration}},
	} {
		out, err := askJobHost(t, s, tc.req)
		if err == nil || !strings.HasPrefix(out, serviceRefused) {
			t.Errorf("%s: answered %q, %v; want a refusal", tc.why, out, err)
		}
	}
	// A field the service does not know, such as a start script of the
	// sender's own, is refused too.
	var out bytes.Buffer
	in := strings.NewReader(`{"version":"runner-up/1","op":"run","place":"win-pc-1","cores":2,"memoryMB":4096,"registration":"` + registration + `","start":"calc.exe"}` + "\n")
	if err := s.Serve(context.Background(), in, &out); err == nil || !strings.HasPrefix(out.String(), serviceRefused) {
		t.Errorf("a request with a start script of its own was answered %q, %v", out.String(), err)
	}
	if h.started() != 0 {
		t.Errorf("a refused request started a job")
	}
}

func TestLeftoverAccountIsDeletedBeforeTheNextJob(t *testing.T) {
	h := newFakeHost()
	s := newTestServer(t, h)
	// A power cut during a job: its account and record stay.
	sid, _ := h.CreateAccount("rujob-0a0b0c0d", nil)
	s.record(Account{Name: "rujob-0a0b0c0d", SID: sid, Place: "win-pc-1"}, false)
	// Cut between recording a name and making the account.
	s.record(Account{Name: "rujob-0d0e0f10", Place: "win-pc-2"}, false)
	h.CreateAccount("rujob-0d0e0f10", nil)
	// An account the service never recorded, such as one made by hand.
	h.accounts["rujob-ffffffff"] = "S-1-5-21-9-9-9-1001"

	restarted := NewServer(s.opts, h, s.log)
	if err := restarted.Sweep(""); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"rujob-0a0b0c0d", "rujob-0d0e0f10"} {
		if _, ok := h.accounts[n]; ok {
			t.Errorf("the restart left %s", n)
		}
		if got := stepsOf(h.steps(), n); strings.Join(got[len(got)-len(cleanupOrder):], " ") != strings.Join(cleanupOrder, " ") {
			t.Errorf("%s was cleaned with %q, want %q", n, got, cleanupOrder)
		}
	}
	if h.accounts["rujob-ffffffff"] == "" || len(stepsOf(h.steps(), "rujob-ffffffff")) != 0 {
		t.Errorf("the sweep touched an account it never recorded: %v", stepsOf(h.steps(), "rujob-ffffffff"))
	}
	if as, _ := restarted.load(); len(as) != 0 {
		t.Errorf("records left after the sweep: %v", as)
	}
}

func TestNameTakenByAnotherAccountIsNeverDeleted(t *testing.T) {
	h := newFakeHost()
	s := newTestServer(t, h)
	orig := accountNameFunc
	accountNameFunc = func() (string, error) { return "rujob-12345678", nil }
	defer func() { accountNameFunc = orig }()
	h.accounts["rujob-12345678"] = "S-1-5-21-7-7-7-1001"
	if _, err := askJobHost(t, s, runRequest("win-pc-1")); err == nil {
		t.Fatal("a job ran under a name another account holds")
	}
	if h.accounts["rujob-12345678"] != "S-1-5-21-7-7-7-1001" {
		t.Fatal("the service deleted an account it did not make")
	}
	for _, c := range h.steps() {
		if !strings.HasPrefix(c, "create ") {
			t.Errorf("the service went on to %q after the name was taken", c)
		}
	}
	if as, _ := s.load(); len(as) != 0 {
		t.Errorf("the service kept a record of an account it did not make: %v", as)
	}
}

// An account made whose SID could not be read must not drop out of the
// record, or nothing would ever delete it.
func TestAccountMadeButNotReadIsDeletedByTheNextSweep(t *testing.T) {
	h := newFakeHost()
	h.lostSID = true
	s := newTestServer(t, h)
	if _, err := askJobHost(t, s, runRequest("win-pc-1")); err == nil {
		t.Fatal("a job ran without its account's SID")
	}
	if len(h.accounts) != 1 {
		t.Fatalf("accounts %v, want the one made", h.accounts)
	}
	h.lostSID = false
	if err := s.Sweep("win-pc-1"); err != nil {
		t.Fatal(err)
	}
	if len(h.accounts) != 0 {
		t.Fatalf("the sweep left %v", h.accounts)
	}
}

func TestPlaceWhoseCleanupFailedTakesNoJobUntilASweepSucceeds(t *testing.T) {
	h := newFakeHost()
	h.fail["delete-profile"] = 2
	s := newTestServer(t, h)
	if _, err := askJobHost(t, s, runRequest("win-pc-1")); err == nil {
		t.Fatal("a job whose cleanup failed reported success")
	}
	creates := func() int {
		n := 0
		for _, c := range h.steps() {
			if strings.HasPrefix(c, "create ") {
				n++
			}
		}
		return n
	}
	// The next request's sweep fails again: no new account is made.
	out, err := askJobHost(t, s, runRequest("win-pc-1"))
	if err == nil || creates() != 1 {
		t.Fatalf("a dirty place took a job (%d accounts made): %s", creates(), out)
	}
	if !strings.Contains(out, "refused: place win-pc-1 is not clean") {
		t.Errorf("the refusal did not say why: %s", out)
	}
	// The other place is unaffected.
	if _, err := askJobHost(t, s, runRequest("win-pc-2")); err != nil {
		t.Fatalf("place win-pc-2 refused a job: %v", err)
	}
	// Once the sweep succeeds, the place runs again.
	if _, err := askJobHost(t, s, runRequest("win-pc-1")); err != nil {
		t.Fatalf("place win-pc-1 still refused after its leftovers were deleted: %v", err)
	}
	if len(h.accounts) != 0 {
		t.Errorf("accounts %v after a clean sweep", h.accounts)
	}
}

func TestJobIsStoppedAndDeletedWhenTheAgentGoes(t *testing.T) {
	h := newFakeHost()
	h.block = true
	s := newTestServer(t, h)
	b, _ := runRequest("win-pc-1").encode()
	in, w := io.Pipe()
	go w.Write(b)
	done := make(chan error)
	go func() { done <- s.Serve(context.Background(), in, io.Discard) }()
	waitStarted(t, h, 1)
	// The agent's end of the pipe closes.
	w.Close()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the job kept running after the agent went")
	}
	name := h.jobs[0].name
	got := strings.Join(stepsOf(h.steps(), name), " ")
	if want := "create prepare start stop close " + strings.Join(cleanupOrder, " "); got != want {
		t.Fatalf("%s went through %q, want %q", name, got, want)
	}
}

func TestRefusesASecondJobInABusyPlace(t *testing.T) {
	h := newFakeHost()
	h.block = true
	s := newTestServer(t, h)
	b, _ := runRequest("win-pc-1").encode()
	in, w := io.Pipe()
	go w.Write(b)
	done := make(chan error)
	go func() { done <- s.Serve(context.Background(), in, io.Discard) }()
	waitStarted(t, h, 1)
	if out, err := askJobHost(t, s, runRequest("win-pc-1")); err == nil || !strings.Contains(out, "already runs a job") {
		t.Errorf("a second job in a busy place was not refused: %v %s", err, out)
	}
	// A clean request waits for the place's turn, then gives up.
	if out, err := askJobHost(t, s, JobRequest{Version: jobRequestVersion, Op: "clean", Place: "win-pc-1"}); err == nil || !strings.Contains(out, "still running a job") {
		t.Errorf("a clean of a busy place did not wait and refuse: %v %s", err, out)
	}
	w.Close()
	testrun.Receive(t, done, "the service to end once the agent went")
}

// The agent's side against the service itself, as over the pipe: a job runs
// to its end, and closing the agent ends the job and deletes its account.
func TestAgentAndServiceOverThePipe(t *testing.T) {
	h := newFakeHost()
	s := newTestServer(t, h)
	// The service disconnects the pipe once it has answered, as handle does.
	connect := func() net.Conn {
		agent, service := net.Pipe()
		go func() { s.Serve(context.Background(), service, service); service.Close() }()
		return agent
	}
	agent := connect()
	var out bytes.Buffer
	if err := askService(context.Background(), agent, runRequest("win-pc-1"), &out); err != nil {
		t.Fatalf("a job that ran to its end failed: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "Running job: build") {
		t.Errorf("the job's output did not reach the agent:\n%s", out.String())
	}

	h.block = true
	agent, service := net.Pipe()
	served := make(chan struct{})
	go func() { s.Serve(context.Background(), service, service); service.Close(); close(served) }()
	ctx, cancel := context.WithCancel(context.Background())
	asked := make(chan error)
	go func() { asked <- askService(ctx, agent, runRequest("win-pc-1"), io.Discard) }()
	waitStarted(t, h, 2)
	// The coordinator stopped the place: the agent's input closed.
	cancel()
	if err := testrun.Receive(t, asked, "the agent to end once its place stopped"); err != nil {
		t.Errorf("a stopped job failed the agent: %v", err)
	}
	select {
	case <-served:
	case <-time.After(5 * time.Second):
		t.Fatal("the service kept the job after the agent closed")
	}
	if len(h.accounts) != 0 {
		t.Errorf("accounts left after the agent stopped the job: %v", h.accounts)
	}

	// A refusal is the agent's error.
	h.fail["delete-profile"] = 1
	h.accounts["rujob-0a0b0c0d"] = "S-1-5-21-1-2-3-9999"
	s.record(Account{Name: "rujob-0a0b0c0d", SID: "S-1-5-21-1-2-3-9999", Place: "win-pc-3"}, false)
	err := askService(context.Background(), connect(), JobRequest{Version: jobRequestVersion, Op: "clean", Place: "win-pc-3"}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "place win-pc-3 is not clean") {
		t.Errorf("a failed clean gave the agent %v", err)
	}
}

// Intent (the audit found that a probe, clean or update whose context ended
// before the service answered counted as success, so a timed-out probe
// reported the service ready): only a run, which the agent stops on purpose
// as every place does, ends well when its context ends; any other request
// without the service's answer is an error.
func TestOnlyAStoppedRunEndsWellWithoutTheServicesAnswer(t *testing.T) {
	for _, op := range []string{"probe", "clean", "update", "run"} {
		agent, service := net.Pipe()
		// A service that takes the request and never answers.
		go io.Copy(io.Discard, service)
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		req := JobRequest{Version: jobRequestVersion, Op: op, Place: "win-pc-1"}
		var body io.Reader
		if op == "update" {
			req.ServiceUpdate = ServiceUpdate{Archive: "runner-up_9.0.2_windows_amd64.zip", Size: 4}
			body = strings.NewReader("zip!")
		}
		err := askServiceWith(ctx, agent, req, body, io.Discard)
		cancel()
		service.Close()
		if op == "run" && err != nil {
			t.Errorf("a run the agent stopped failed: %v", err)
		}
		if op != "run" && (err == nil || !errors.Is(err, context.DeadlineExceeded)) {
			t.Errorf("a %s the service never answered gave %v, want a timeout", op, err)
		}
	}
}

// Intent (README, "Windows machines"): a job account's password is long,
// never repeats, fits LogonUser and meets Windows's complexity rule. Windows
// asks for characters from three of the classes upper case, lower case, digit
// and symbol; a random draw can miss a class, so every password must carry
// all four.
func TestPasswordsAreLongRandomAndMeetWindowsComplexity(t *testing.T) {
	seen := map[string]bool{}
	for range 2000 {
		p, err := newPassword()
		if err != nil {
			t.Fatal(err)
		}
		s := utf16ToString(p)
		if len(p) < 64 || len(p) > 127 {
			t.Fatalf("password %d long; want at least 64, and LogonUser takes at most 127", len(p))
		}
		if seen[s] {
			t.Fatalf("a password repeated after %d", len(seen))
		}
		seen[s] = true
		var upper, lower, digit, symbol bool
		for _, r := range s {
			if r <= ' ' || r > '~' {
				t.Fatalf("password holds %q, which is not printable ASCII", r)
			}
			switch {
			case unicode.IsUpper(r):
				upper = true
			case unicode.IsLower(r):
				lower = true
			case unicode.IsDigit(r):
				digit = true
			default:
				symbol = true
			}
		}
		if !upper || !lower || !digit || !symbol {
			t.Fatalf("password lacks a class: upper %v, lower %v, digit %v, symbol %v", upper, lower, digit, symbol)
		}
	}
}

func utf16ToString(p []uint16) string {
	r := make([]rune, len(p))
	for i, c := range p {
		r[i] = rune(c)
	}
	return string(r)
}

// A job's files fill every value of the start script, and the fork guard
// runs runner-up's own fork-guard command. What the start script does when
// it runs - the pin, the registration and the hook - is
// TestAccountJobStartScriptRunsOnlyThePinnedRunner's, on Windows.
func TestAccountJobFiles(t *testing.T) {
	files, _ := testFiles(JobRequest{})
	start := string(files[startFile])
	if regexp.MustCompile(`@[A-Z_0-9]+@`).MatchString(start) {
		t.Errorf("the start script has a value left unfilled:\n%s", start)
	}
	if g := string(files[guardFile]); g != "& 'C:\\Program Files\\runner-up\\runner-up.exe' fork-guard\nexit $LASTEXITCODE\n" {
		t.Errorf("the fork guard is %q", g)
	}
	forks, _ := testFiles(JobRequest{AllowForks: true})
	if _, ok := forks[guardFile]; ok || strings.Contains(string(forks[startFile]), "ACTIONS_RUNNER_HOOK_JOB_STARTED") {
		t.Errorf("a place that allows forks still has the fork guard")
	}
}

// signedRelease is release's test fixture: checksums.txt for runner-up
// v9.0.2, signed by a throwaway key whose public half is test-key.pub, and
// the archives it lists.
func signedRelease(t *testing.T) (key ed25519.PublicKey, checksums, sig []byte, archive func(name string) []byte) {
	t.Helper()
	read := func(name string) []byte {
		b, err := os.ReadFile(filepath.Join("..", "release", "testdata", name))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	k, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(read("test-key.pub"))))
	if err != nil {
		t.Fatal(err)
	}
	return ed25519.PublicKey(k), read("checksums.txt"), read("checksums.txt.sig"), read
}

// Intent (README, "Updating runner-up"): handed a release the way the
// coordinator hands it to `runner-up agent update-service`, the service
// installs it only when the signing key vouches for that very archive for its
// own platform, only when it is newer than the service, and never while a place
// runs a job; once it installs one, it takes no job until it restarts as it.
func TestTheServiceInstallsOnlyANewerReleaseTheSigningKeySigned(t *testing.T) {
	key, checksums, sig, archive := signedRelease(t)
	var installed []string
	h := newFakeHost()
	s := NewServer(Options{Records: filepath.Join(t.TempDir(), "job-accounts.json"), Files: testFiles, CleanWait: time.Second,
		Platform: "windows-amd64", Keys: []ed25519.PublicKey{key},
		Update: func(v string, b []byte) error {
			if !bytes.Equal(b, archive("runner-up-v9.0.2-windows-amd64.zip")) {
				t.Errorf("the service installed %d bytes that are not the signed archive", len(b))
			}
			installed = append(installed, v)
			return nil
		}}, h, slog.New(slog.NewTextHandler(io.Discard, nil)))
	// What the coordinator writes to the agent: a line describing the
	// release, then the archive.
	hand := func(name string, body, sig []byte) (string, int) {
		head, err := json.Marshal(ServiceUpdate{Archive: name, Size: int64(len(body)), Checksums: string(checksums),
			Signature: base64.StdEncoding.EncodeToString(sig)})
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		code := updateServiceMain(bytes.NewReader(append(append(head, '\n'), body...)), &out,
			func(ctx context.Context, u ServiceUpdate, body io.Reader, out io.Writer) error {
				agent, service := net.Pipe()
				go func() { s.Serve(context.Background(), service, service); service.Close() }()
				return askServiceWith(ctx, agent, JobRequest{Version: jobRequestVersion, Op: "update", ServiceUpdate: u}, body, out)
			})
		return out.String(), code
	}
	zip := archive("runner-up-v9.0.2-windows-amd64.zip")
	refused := func(what, name string, body, sig []byte, why string) {
		t.Helper()
		out, code := hand(name, body, sig)
		if code == ExitDone || !strings.Contains(out, why) {
			t.Errorf("%s: the agent exited %d, want a refusal saying %q:\n%s", what, code, why, out)
		}
		if len(installed) != 0 {
			t.Fatalf("%s: the service installed %v", what, installed)
		}
	}
	tampered := bytes.Clone(zip)
	tampered[len(tampered)/2] ^= 1
	refused("an archive changed after signing", "runner-up-v9.0.2-windows-amd64.zip", tampered, sig, "the signed checksums list")
	forged := bytes.Clone(sig)
	forged[0] ^= 1
	refused("checksums the key did not sign", "runner-up-v9.0.2-windows-amd64.zip", zip, forged, "did not sign these checksums")
	refused("another platform's signed archive", "runner-up-v9.0.2-linux-amd64.tar.gz", archive("runner-up-v9.0.2-linux-amd64.tar.gz"), sig, "windows-amd64")
	running := version.Version
	version.Version = "v9.0.2"
	refused("the version the service runs", "runner-up-v9.0.2-windows-amd64.zip", zip, sig, "installs only a newer release")
	version.Version = running

	// A place running a job keeps the service as it is.
	h.block = true
	b, _ := runRequest("win-pc-1").encode()
	in, w := io.Pipe()
	go w.Write(b)
	done := make(chan error)
	go func() { done <- s.Serve(context.Background(), in, io.Discard) }()
	waitStarted(t, h, 1)
	refused("a release while a job runs", "runner-up-v9.0.2-windows-amd64.zip", zip, sig, "1 places run or clean up a job")
	w.Close()
	testrun.Receive(t, done, "the service to end once the agent went")

	out, code := hand("runner-up-v9.0.2-windows-amd64.zip", zip, sig)
	if code != ExitDone || !strings.Contains(out, "updating to v9.0.2") || !slices.Equal(installed, []string{"v9.0.2"}) {
		t.Fatalf("a newer signed release: the agent exited %d and the service installed %v:\n%s", code, installed, out)
	}
	if out, err := askJobHost(t, s, runRequest("win-pc-2")); err == nil || !strings.Contains(out, "the service is updating") {
		t.Errorf("the service took a job after installing a release: %v %s", err, out)
	}
}

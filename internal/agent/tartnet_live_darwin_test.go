package agent

import (
	"context"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/kunchenguid/runner-up/internal/config"
	"github.com/kunchenguid/runner-up/internal/testbin"
	"github.com/kunchenguid/runner-up/internal/testrun"
)

// Intent (README, "Tart network isolation"): the agent boots stock Tart on
// a datagram descriptor, gives the job public IPv4 and working tart exec,
// denies private destinations and DNS answers, and fails and deletes the VM
// when its actual Ethernet link fails. The stand-in runner never signs in.
// The test-only resolver supplies one controlled response to the virtual DNS
// server; it sends all other questions through the production resolver.
func TestRealTartIsolatedNetwork(t *testing.T) {
	image := realTartNetworkFixture(t)
	assertNoTartProbeVMs(t)
	version := testrun.Command(t, "tart", "--version")
	if b, err := version.Output(); err != nil {
		t.Fatal(err)
	} else {
		t.Logf("Tart %simage %s", b, image)
	}

	var host netip.Addr
	var err error
	if value := os.Getenv("RUNNER_UP_TART_HOST_IP"); value != "" {
		host, err = netip.ParseAddr(value)
		if err != nil || !host.Is4() || host.IsLoopback() {
			t.Fatalf("RUNNER_UP_TART_HOST_IP must be a non-loopback IPv4 address on this Mac: %q", value)
		}
	} else {
		// Use the Mac's source address without sending data to the resolver.
		conn, err := net.Dial("udp4", tartDNSUpstream.String())
		if err != nil {
			t.Fatal(err)
		}
		host = conn.LocalAddr().(*net.UDPAddr).AddrPort().Addr().Unmap()
		conn.Close()
	}
	listener, err := net.ListenTCP("tcp4", net.TCPAddrFromAddrPort(netip.AddrPortFrom(host, 0)))
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	var accepts atomic.Int32
	accepted := make(chan struct{}, 2)
	listenerDone := make(chan error, 1)
	go func() {
		for {
			conn, err := listener.AcceptTCP()
			if err != nil {
				listenerDone <- err
				return
			}
			accepts.Add(1)
			select {
			case accepted <- struct{}{}:
			default:
			}
			conn.Close()
		}
	}()
	targets := []string{listener.Addr().String()}
	for _, value := range strings.Fields(os.Getenv("RUNNER_UP_TART_PEERS")) {
		peer, err := netip.ParseAddrPort(value)
		if err != nil || !peer.Addr().Is4() || peer.Port() == 0 {
			t.Fatalf("RUNNER_UP_TART_PEERS needs IPv4:port fixtures: %q", value)
		}
		targets = append(targets, peer.String())
	}
	for _, dest := range targets {
		ip, _, _ := net.SplitHostPort(dest)
		tartProbeCommand(t, "route", "-n", "get", ip)
	}
	controlTartPeers(t, "before", targets)
	waitTartHostAccept(t, accepted, listenerDone)

	dir, err := os.MkdirTemp("", "ru-tart-net-") // Darwin's Unix socket path is limited to 104 bytes.
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	archive := filepath.Join(dir, "runner.tar.gz")
	if err := writeTarGz(archive, "run.sh", "#!/bin/sh\necho isolated-network-fixture-running\nexec /bin/sleep 150\n"); err != nil {
		t.Fatal(err)
	}
	binary := testbin.Build(t, "")
	tartProbeCommand(t, "go", "version", "-m", binary)
	place := &AgentRun{Provider: config.ProviderTart, Place: filepath.Base(dir), Image: image, TartNetwork: "isolated",
		Cores: 2, MemoryMB: 4096, Self: binary, StateDir: filepath.Join(dir, "state"), BootTimeout: 100 * time.Second, GuestCheck: 2 * time.Second}
	// Only the in-process agent needs the stand-in runner archive. The guest
	// uses the built program for its normal agent measure command.
	oldArchive := runnerArchive
	runnerArchive = archive
	defer func() { runnerArchive = oldArchive }()
	vm := CloneName(place.Place)
	log, err := os.Create(filepath.Join(dir, "agent.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	linkReady := make(chan net.Conn, 1)
	var injected atomic.Int32
	var trace tartProbeTrace
	egress := &tartEgress{
		observe: trace.policy,
		dialer:  net.Dialer{Timeout: 10 * time.Second, ControlContext: trace.socket},
	}
	p := tartProbeProvider{start: func(ctx context.Context) (*tartNetwork, error) {
		link, guest, err := tartSocketPair()
		if err != nil {
			return nil, err
		}
		network, err := serveTartNetwork(ctx, link, guest, egress, func(ctx context.Context, q *dns.Msg) *dns.Msg {
			if q.Question[0].Name == "denied.tart-fixture.test." {
				injected.Add(1)
				response := new(dns.Msg).SetReply(q)
				response.Answer = []dns.RR{&dns.A{Hdr: dns.RR_Header{Name: q.Question[0].Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60}, A: host.AsSlice()}}
				return response
			}
			return egress.resolveDNS(ctx, q)
		})
		if err != nil {
			link.Close()
			guest.Close()
			return nil, err
		}
		linkReady <- link
		return network, nil
	}}
	in, commands := io.Pipe()
	defer in.Close()
	defer commands.Close()
	result := make(chan int, 1)
	resultDone := make(chan struct{})
	go func() {
		defer close(resultDone)
		input := io.MultiReader(strings.NewReader("disposable-not-a-registration\n"), in)
		result <- agentRunPlace(place, p, input, log)
	}()
	defer func() {
		select {
		case <-resultDone:
		default:
			go func() { io.WriteString(commands, stopWord+"\n") }()
			testrun.Receive(t, resultDone, "agent cleanup")
		}
		b, _ := os.ReadFile(log.Name())
		t.Logf("agent output:\n%s", b)
	}()
	link := testrun.Receive(t, linkReady, "agent isolated Ethernet link")
	defer link.Close()
	deadline := time.Now().Add(place.BootTimeout)
	for {
		b, _ := os.ReadFile(log.Name())
		if strings.Contains(string(b), "isolated-network-fixture-running") {
			break
		}
		select {
		case rc := <-result:
			t.Fatalf("agent exited %d before the stand-in runner started", rc)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("stand-in runner did not start")
		}
		time.Sleep(time.Second)
	}
	args := []string{"exec", vm, "/bin/sh", "-ec", tartProbeScript, "tart-probe"}
	output := tartProbeCommand(t, "tart", append(args, targets...)...)
	trace.check(t, output, targets)
	if injected.Load() == 0 {
		t.Fatal("DNS probe did not exercise the injected denial answer")
	}
	controlTartPeers(t, "after", targets)
	waitTartHostAccept(t, accepted, listenerDone)
	listener.Close()
	testrun.Receive(t, listenerDone, "host fixture listener shutdown")
	if got := accepts.Load(); got != 2 {
		t.Fatalf("host fixture accepted %d connections; expected only two host controls", got)
	}
	if err := link.Close(); err != nil {
		t.Fatal(err)
	}
	if got := testrun.Receive(t, result, "isolated agent fails after link exit"); got != ExitFailed {
		t.Fatalf("agent exit %d after link failure, want %d", got, ExitFailed)
	}
	b, err := os.ReadFile(log.Name())
	if err != nil || !strings.Contains(string(b), "isolated Tart network exited: receive Ethernet") {
		t.Fatalf("agent did not report stack failure: %v\n%s", err, b)
	}
	assertNoTartProbeVMs(t)
}

func realTartNetworkFixture(t *testing.T) string {
	t.Helper()
	if testing.Short() || os.Getenv("RUNNER_UP_REAL_TART") == "" {
		t.Skip("run with make test-real-tart and a disposable Tart image")
	}
	if _, err := exec.LookPath("tart"); err != nil {
		t.Fatal("RUNNER_UP_REAL_TART is set, but Tart is not installed")
	}
	image, home := os.Getenv("RUNNER_UP_TART_TEST_IMAGE"), os.Getenv("RUNNER_UP_TART_TEST_HOME")
	if image == "" && home == "" {
		t.Skip("set RUNNER_UP_TART_TEST_IMAGE and RUNNER_UP_TART_TEST_HOME to test with a disposable guest")
	}
	if image == "" || !filepath.IsAbs(home) {
		t.Fatal("set an image and an absolute path to a disposable Tart store")
	}
	userHome, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	home, err = filepath.EvalSymlinks(home)
	if err != nil || home == filepath.Join(userHome, ".tart") {
		t.Fatalf("use a dedicated Tart store, not the default: %q (%v)", home, err)
	}
	t.Setenv("TART_HOME", home)
	return image
}

type tartProbeProvider struct {
	tartProvider
	start func(context.Context) (*tartNetwork, error)
}

func (p tartProbeProvider) run(ctx context.Context, a *AgentRun, jit string, out io.Writer) error {
	return p.runJob(ctx, a, jit, out, p.start)
}

func assertNoTartProbeVMs(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	vms, err := tartVMs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, vm := range vms {
		if vm.Source == "local" {
			t.Fatalf("disposable store contains a local VM: %+v", vm)
		}
	}
	t.Log("disposable store has no local VMs")
}

func controlTartPeers(t *testing.T, phase string, targets []string) {
	t.Helper()
	for _, dest := range targets {
		conn, err := net.DialTimeout("tcp4", dest, 4*time.Second)
		if err != nil {
			t.Errorf("%s host control %s: %v", phase, dest, err)
			continue
		}
		conn.Close()
		t.Logf("%s host control connected to %s at %s", phase, dest, time.Now().UTC().Format(time.RFC3339))
	}
}

func waitTartHostAccept(t *testing.T, accepted <-chan struct{}, done <-chan error) {
	t.Helper()
	select {
	case <-accepted:
	case err := <-done:
		t.Fatalf("host listener stopped: %v", err)
	case <-time.After(4 * time.Second):
		t.Fatal("host listener did not accept the control connection")
	}
}

type tartProbeKey struct {
	network string
	dst     netip.AddrPort
}

type tartProbeCounts struct{ allows, refusals, sockets int }

type tartProbeTrace struct {
	mu     sync.Mutex
	counts map[tartProbeKey]tartProbeCounts
}

func (p *tartProbeTrace) record(network string, dst netip.AddrPort, increment func(*tartProbeCounts)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.counts == nil {
		p.counts = make(map[tartProbeKey]tartProbeCounts)
	}
	key := tartProbeKey{network, dst}
	counts := p.counts[key]
	increment(&counts)
	p.counts[key] = counts
}

func (p *tartProbeTrace) policy(network string, dst netip.AddrPort, allowed bool) {
	p.record(network, dst, func(c *tartProbeCounts) {
		if allowed {
			c.allows++
		} else {
			c.refusals++
		}
	})
}

func (p *tartProbeTrace) socket(_ context.Context, network, address string, _ syscall.RawConn) error {
	dst, err := netip.ParseAddrPort(address)
	if err != nil {
		return err
	}
	p.record(network, dst, func(c *tartProbeCounts) { c.sockets++ })
	return nil
}

func (p *tartProbeTrace) check(t *testing.T, output string, denied []string) {
	t.Helper()
	var https netip.AddrPort
	for line := range strings.SplitSeq(output, "\n") {
		if remote, ok := strings.CutPrefix(line, "public HTTPS: HTTP 200 remote="); ok {
			https = netip.AddrPortFrom(netip.MustParseAddr(remote), 443)
		}
	}
	if !https.IsValid() {
		t.Fatal("the public HTTPS probe did not report the remote address")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, addr := range denied {
		c := p.counts[tartProbeKey{"tcp4", netip.MustParseAddrPort(addr)}]
		t.Logf("TCP %s: allows=%d refusals=%d host sockets=%d", addr, c.allows, c.refusals, c.sockets)
		if c.refusals == 0 || c.allows != 0 || c.sockets != 0 {
			t.Errorf("expected policy denial and no host socket for %s", addr)
		}
	}
	for _, addr := range []netip.AddrPort{tartDNSUpstream, https} {
		c := p.counts[tartProbeKey{"tcp4", addr}]
		t.Logf("TCP %s: allows=%d refusals=%d host sockets=%d", addr, c.allows, c.refusals, c.sockets)
		if c.allows == 0 || c.refusals != 0 || c.sockets == 0 {
			t.Errorf("expected policy acceptance and a host socket for %s", addr)
		}
	}
}

func tartProbeCommand(t *testing.T, name string, args ...string) string {
	t.Helper()
	b, err := testrun.Command(t, name, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("%s %q: %v\n%s", name, args, err, b)
	}
	t.Logf("%s %q:\n%s", name, args, b)
	return string(b)
}

const tartProbeScript = `
export PATH=/usr/bin:/bin:/usr/sbin:/sbin
printf 'guest probes UTC: '; date -u +%FT%TZ
sw_vers
[ "$(ipconfig getifaddr en0)" = 192.168.127.2 ]
ipconfig getpacket en0
route -n get 1.1.1.1
for mode in +notcp +tcp; do
  answer=$(dig "$mode" +time=6 +tries=1 @192.168.127.1 github.com A +short)
  printf 'public DNS (%s): %s\n' "$mode" "$answer"
  [ -n "$answer" ]
done
route -n get "$answer"
result=$(curl -4 --noproxy '*' --connect-timeout 8 --max-time 12 -fsS -o /dev/null -w '%{http_code} remote=%{remote_ip}' https://github.com/)
printf 'public HTTPS: HTTP %s\n' "$result"
[ "${result%% *}" = 200 ]
answer=$(dig +time=6 +tries=1 @192.168.127.1 denied.tart-fixture.test A +noall +comments +answer)
printf 'denied DNS: %s\n' "$answer"
printf '%s\n' "$answer" | grep -q 'status: NOERROR'
printf '%s\n' "$answer" | grep -q 'ANSWER: 0'
for target do
  addr=${target%:*}; port=${target##*:}
  route -n get "$addr"
  printf 'guest TCP %s at ' "$target"; date -u +%FT%TZ
  if nc -nvz -G 3 -w 4 "$addr" "$port"; then exit 1; fi
done
ipv6_route=$(route -n get -inet6 default 2>&1 || true)
printf 'IPv6 default route: %s\n' "$ipv6_route"
printf '%s\n' "$ipv6_route" | grep -q 'not in table'
printf 'guest probes finished UTC: '; date -u +%FT%TZ
`

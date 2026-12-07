package agent

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/netip"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/insomniacslk/dhcp/dhcpv4"
	"github.com/miekg/dns"
	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/checksum"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/link/channel"
	"gvisor.dev/gvisor/pkg/tcpip/link/ethernet"
	"gvisor.dev/gvisor/pkg/tcpip/network/arp"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/udp"
)

// The stand-in guest: Tart's end of the agent's datagram link, driven by a
// second gVisor stack that plays the VM's network card, plus a copy of
// every frame the agent sent for raw checks. Nothing here touches Tart.
const guestMAC = tcpip.LinkAddress("\x02\x00\x00\x00\x7f\x02")

type tartGuestFixture struct {
	t        *testing.T
	ctx      context.Context
	stack    *stack.Stack
	link     net.Conn // Tart's end of the socketpair
	tartEnd  *os.File // the descriptor the agent would pass to Tart
	agentEnd net.Conn // the agent's end, which the stack reads
	network  *tartNetwork
	mu       sync.Mutex
	frames   [][]byte // every frame the agent sent, in order
	seen     chan struct{}
}

func startTartGuestFixture(t *testing.T, egress *tartEgress, resolve func(context.Context, *dns.Msg) *dns.Msg) *tartGuestFixture {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	agentLink, tartEnd, err := tartSocketPair()
	if err != nil {
		t.Fatal(err)
	}
	guestLink, err := net.FileConn(tartEnd)
	if err != nil {
		t.Fatal(err)
	}
	network, err := serveTartNetwork(ctx, agentLink, tartEnd, egress, resolve)
	if err != nil {
		t.Fatal(err)
	}
	s := stack.New(stack.Options{
		NetworkProtocols:   []stack.NetworkProtocolFactory{arp.NewProtocol, ipv4.NewProtocol},
		TransportProtocols: []stack.TransportProtocolFactory{tcp.NewProtocol, udp.NewProtocol},
	})
	frames := channel.New(256, tartFrameSize, guestMAC)
	if err := s.CreateNIC(1, ethernet.New(frames)); err != nil {
		t.Fatal(err)
	}
	g := &tartGuestFixture{t: t, ctx: ctx, stack: s, link: guestLink, tartEnd: tartEnd, agentEnd: agentLink, network: network, seen: make(chan struct{}, 1024)}
	go func() {
		buf := make([]byte, tartFrameSize+1)
		for {
			n, err := guestLink.Read(buf)
			if err != nil {
				return
			}
			frame := bytes.Clone(buf[:n])
			g.mu.Lock()
			g.frames = append(g.frames, frame)
			g.mu.Unlock()
			select {
			case g.seen <- struct{}{}:
			default:
			}
			pkt := stack.NewPacketBuffer(stack.PacketBufferOptions{Payload: buffer.MakeWithData(frame)})
			frames.InjectInbound(0, pkt)
			pkt.DecRef()
		}
	}()
	go func() {
		for {
			pkt := frames.ReadContext(ctx)
			if pkt == nil {
				return
			}
			view := pkt.ToView()
			pkt.DecRef()
			guestLink.Write(view.AsSlice())
			view.Release()
		}
	}()
	t.Cleanup(func() {
		cancel()
		guestLink.Close()
		s.Destroy()
		frames.Close()
	})
	return g
}

// configureLease gives the guest the address the agent's DHCP leased, as
// the VM's network stack would, with the agent as its default route.
func (g *tartGuestFixture) configureLease() {
	g.t.Helper()
	if err := g.stack.AddProtocolAddress(1, tcpip.ProtocolAddress{
		Protocol:          ipv4.ProtocolNumber,
		AddressWithPrefix: tcpip.AddressWithPrefix{Address: tcpip.AddrFrom4(tartLease.As4()), PrefixLen: 24},
	}, stack.AddressProperties{}); err != nil {
		g.t.Fatal(err)
	}
	g.stack.SetRouteTable([]tcpip.Route{{Destination: header.IPv4EmptySubnet, Gateway: tcpip.AddrFrom4(tartGateway.As4()), NIC: 1}})
}

// write sends one raw Ethernet frame as the VM's card would.
func (g *tartGuestFixture) write(frame []byte) {
	g.t.Helper()
	if _, err := g.link.Write(frame); err != nil {
		g.t.Fatal(err)
	}
}

// awaitFrame waits for a frame the agent sent that match accepts, or
// returns nil after timeout.
func (g *tartGuestFixture) awaitFrame(timeout time.Duration, match func([]byte) bool) []byte {
	deadline := time.After(timeout)
	next := 0
	for {
		g.mu.Lock()
		for ; next < len(g.frames); next++ {
			if match(g.frames[next]) {
				f := g.frames[next]
				g.mu.Unlock()
				return f
			}
		}
		g.mu.Unlock()
		select {
		case <-g.seen:
		case <-deadline:
			return nil
		}
	}
}

func ethernetFrame(dst tcpip.LinkAddress, proto tcpip.NetworkProtocolNumber, payload []byte) []byte {
	frame := make([]byte, header.EthernetMinimumSize+len(payload))
	header.Ethernet(frame).Encode(&header.EthernetFields{SrcAddr: guestMAC, DstAddr: dst, Type: proto})
	copy(frame[header.EthernetMinimumSize:], payload)
	return frame
}

func arpRequest(target netip.Addr) []byte {
	pkt := make([]byte, header.ARPSize)
	a := header.ARP(pkt)
	a.SetIPv4OverEthernet()
	a.SetOp(header.ARPRequest)
	copy(a.HardwareAddressSender(), guestMAC)
	copy(a.ProtocolAddressSender(), tartLease.AsSlice())
	copy(a.ProtocolAddressTarget(), target.AsSlice())
	return ethernetFrame(header.EthernetBroadcastAddress, header.ARPProtocolNumber, pkt)
}

// udpFrame builds an IPv4/UDP frame from src:sport to dst:dport.
func udpFrame(src, dst netip.Addr, sport, dport uint16, payload []byte) []byte {
	pkt := make([]byte, header.IPv4MinimumSize+header.UDPMinimumSize+len(payload))
	ip := header.IPv4(pkt)
	ip.Encode(&header.IPv4Fields{
		TotalLength: uint16(len(pkt)), TTL: 64, Protocol: uint8(header.UDPProtocolNumber),
		SrcAddr: tcpip.AddrFrom4(src.As4()), DstAddr: tcpip.AddrFrom4(dst.As4()),
	})
	ip.SetChecksum(^ip.CalculateChecksum())
	u := header.UDP(pkt[header.IPv4MinimumSize:])
	u.Encode(&header.UDPFields{SrcPort: sport, DstPort: dport, Length: uint16(header.UDPMinimumSize + len(payload))})
	copy(u.Payload(), payload)
	sum := header.PseudoHeaderChecksum(header.UDPProtocolNumber, ip.SourceAddress(), ip.DestinationAddress(), u.Length())
	u.SetChecksum(^u.CalculateChecksum(checksum.Checksum(payload, sum)))
	mac := header.EthernetBroadcastAddress
	if !dst.IsUnspecified() && dst != netip.MustParseAddr("255.255.255.255") {
		mac = tartGatewayMAC
	}
	return ethernetFrame(mac, header.IPv4ProtocolNumber, pkt)
}

// udpPayload returns the UDP payload of an IPv4 frame to dport, or nil.
func udpPayload(frame []byte, dport uint16) []byte {
	if len(frame) < header.EthernetMinimumSize+header.IPv4MinimumSize || header.Ethernet(frame).Type() != header.IPv4ProtocolNumber {
		return nil
	}
	ip := header.IPv4(frame[header.EthernetMinimumSize:])
	if !ip.IsValid(len(ip)) || ip.Protocol() != uint8(header.UDPProtocolNumber) {
		return nil
	}
	u := header.UDP(ip.Payload())
	if len(u) < header.UDPMinimumSize || u.DestinationPort() != dport {
		return nil
	}
	return u.Payload()
}

func (g *tartGuestFixture) dialTCP(dst netip.AddrPort) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(g.ctx, 5*time.Second)
	defer cancel()
	return gonet.DialContextTCP(ctx, g.stack, tcpip.FullAddress{NIC: 1, Addr: tcpip.AddrFrom4(dst.Addr().As4()), Port: dst.Port()}, ipv4.ProtocolNumber)
}

func (g *tartGuestFixture) dialUDP(dst netip.AddrPort) net.Conn {
	g.t.Helper()
	conn, err := gonet.DialUDP(g.stack, nil, &tcpip.FullAddress{NIC: 1, Addr: tcpip.AddrFrom4(dst.Addr().As4()), Port: dst.Port()}, ipv4.ProtocolNumber)
	if err != nil {
		g.t.Fatal(err)
	}
	return conn
}

// Intent (README, "Tart network isolation"): the agent's stack, on the
// datagram link Tart's --net-fd takes, leases the VM one address with
// itself as router and resolver (oracle: RFC 2131 message types and the
// documented lease 192.168.127.2/24), answers ARP for the gateway only, and
// ignores IPv6 frames.
func TestTartIsolatedStackLeasesAndAnswersArpForTheGatewayOnly(t *testing.T) {
	g := startTartGuestFixture(t, &tartEgress{}, func(context.Context, *dns.Msg) *dns.Msg { return nil })
	unspecified, broadcast := netip.MustParseAddr("0.0.0.0"), netip.MustParseAddr("255.255.255.255")
	mac, _ := net.ParseMAC("02:00:00:00:7f:02")

	// An IPv6 frame first: the stack must neither answer nor stop.
	g.write(ethernetFrame(header.EthernetBroadcastAddress, header.IPv6ProtocolNumber, make([]byte, 60)))

	discover, err := dhcpv4.NewDiscovery(mac, dhcpv4.WithTransactionID(dhcpv4.TransactionID{1, 2, 3, 4}))
	if err != nil {
		t.Fatal(err)
	}
	g.write(udpFrame(unspecified, broadcast, 68, 67, discover.ToBytes()))
	offer := awaitDHCP(t, g, dhcpv4.MessageTypeOffer)
	if offer.YourIPAddr.String() != tartLease.String() || offer.Router()[0].String() != tartGateway.String() ||
		offer.DNS()[0].String() != tartGateway.String() || offer.SubnetMask().String() != "ffffff00" ||
		!offer.ServerIdentifier().Equal(net.IP(tartGateway.AsSlice())) {
		t.Fatalf("offer: %s", offer.Summary())
	}
	request, err := dhcpv4.NewRequestFromOffer(offer)
	if err != nil {
		t.Fatal(err)
	}
	g.write(udpFrame(unspecified, broadcast, 68, 67, request.ToBytes()))
	ack := awaitDHCP(t, g, dhcpv4.MessageTypeAck)
	if ack.YourIPAddr.String() != tartLease.String() || ack.IPAddressLeaseTime(0) != time.Hour {
		t.Fatalf("ack: %s", ack.Summary())
	}
	// A request for any other address, as a guest reusing an old lease
	// from NAT mode would make, is refused.
	stale, err := dhcpv4.NewRequestFromOffer(offer, dhcpv4.WithOption(dhcpv4.OptRequestedIPAddress(net.IP{192, 168, 64, 9})))
	if err != nil {
		t.Fatal(err)
	}
	g.write(udpFrame(unspecified, broadcast, 68, 67, stale.ToBytes()))
	awaitDHCP(t, g, dhcpv4.MessageTypeNak)

	// ARP: the VM probes its own lease for a duplicate (RFC 5227) before
	// using it; the agent must stay silent. It answers for the gateway.
	g.write(arpRequest(tartLease))
	if reply := g.awaitFrame(500*time.Millisecond, arpReplyFor(tartLease)); reply != nil {
		t.Fatalf("the agent claimed the guest's lease: % x", reply)
	}
	g.write(arpRequest(tartGateway))
	reply := g.awaitFrame(2*time.Second, arpReplyFor(tartGateway))
	if reply == nil {
		t.Fatal("no ARP reply for the gateway")
	}
	if a := header.ARP(reply[header.EthernetMinimumSize:]); tcpip.LinkAddress(a.HardwareAddressSender()) != tartGatewayMAC {
		t.Fatalf("the gateway's MAC is % x", a.HardwareAddressSender())
	}
	select {
	case <-g.network.done:
		t.Fatalf("the stack stopped: %v", g.network.err)
	default:
	}
}

func arpReplyFor(ip netip.Addr) func([]byte) bool {
	return func(f []byte) bool {
		if len(f) < header.EthernetMinimumSize+header.ARPSize || header.Ethernet(f).Type() != header.ARPProtocolNumber {
			return false
		}
		a := header.ARP(f[header.EthernetMinimumSize:])
		return a.Op() == header.ARPReply && bytes.Equal(a.ProtocolAddressSender(), ip.AsSlice())
	}
}

func awaitDHCP(t *testing.T, g *tartGuestFixture, kind dhcpv4.MessageType) *dhcpv4.DHCPv4 {
	t.Helper()
	var msg *dhcpv4.DHCPv4
	frame := g.awaitFrame(3*time.Second, func(f []byte) bool {
		payload := udpPayload(f, 68)
		if payload == nil {
			return false
		}
		m, err := dhcpv4.FromBytes(payload)
		if err != nil || m.MessageType() != kind {
			return false
		}
		msg = m
		return true
	})
	if frame == nil {
		t.Fatalf("no DHCP %s from the agent", kind)
	}
	if header.Ethernet(frame).DestinationAddress() != header.EthernetBroadcastAddress {
		t.Fatalf("DHCP %s was not broadcast", kind)
	}
	return msg
}

// Intent (README): the virtual resolver at the gateway serves the guest's
// DNS queries over UDP and TCP, forwards only the question, and strips
// denied answers. The controlled upstream answers with public, private
// and IPv6 addresses; the guest may only see the public one.
func TestTartIsolatedStackServesFilteredDNSToTheGuest(t *testing.T) {
	var upstream struct {
		sync.Mutex
		questions []dns.Msg
	}
	g := startTartGuestFixture(t, &tartEgress{}, func(_ context.Context, q *dns.Msg) *dns.Msg {
		upstream.Lock()
		upstream.questions = append(upstream.questions, *q)
		upstream.Unlock()
		r := new(dns.Msg).SetReply(q)
		for _, text := range []string{"host.fixture.test. 60 IN A 93.184.216.34", "host.fixture.test. 60 IN A 10.0.0.5", "host.fixture.test. 60 IN A 127.0.0.1"} {
			rr, _ := dns.NewRR(text)
			r.Answer = append(r.Answer, rr)
		}
		aaaa, _ := dns.NewRR("host.fixture.test. 60 IN AAAA 2606:4700::1111")
		r.Extra = append(r.Extra, aaaa)
		return r
	})
	g.configureLease()
	gateway := netip.AddrPortFrom(tartGateway, 53)
	query := new(dns.Msg).SetQuestion("host.fixture.test.", dns.TypeA)
	query.SetEdns0(1232, false) // the guest's EDNS record must not reach upstream
	for _, transport := range []string{"udp", "tcp"} {
		t.Run(transport, func(t *testing.T) {
			var conn net.Conn
			var err error
			if transport == "udp" {
				conn = g.dialUDP(gateway)
			} else if conn, err = g.dialTCP(gateway); err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			client := dns.Client{Net: transport, Timeout: 5 * time.Second}
			response, _, err := client.ExchangeWithConn(query, &dns.Conn{Conn: conn})
			if err != nil {
				t.Fatal(err)
			}
			var answers []string
			for _, rr := range response.Answer {
				answers = append(answers, rr.(*dns.A).A.String())
			}
			if response.Id != query.Id || strings.Join(answers, " ") != "93.184.216.34" || len(response.Extra) != 0 {
				t.Fatalf("the guest saw:\n%s", response)
			}
		})
	}
	upstream.Lock()
	defer upstream.Unlock()
	if len(upstream.questions) != 2 {
		t.Fatalf("upstream saw %d questions", len(upstream.questions))
	}
	for _, q := range upstream.questions {
		if len(q.Extra) != 0 || !q.RecursionDesired || q.Question[0].Name != "host.fixture.test." {
			t.Fatalf("upstream received %s", q.String())
		}
	}
}

// Intent (README): a job's TCP connection to a public IPv4 address is
// relayed from a host socket, while one to the Mac itself or a loopback
// service is refused, and UDP to a denied address never opens a socket.
// The public connection's kernel socket is redirected to a local echo
// server inside Dialer.ControlContext, after the policy decided, so no
// data leaves this Mac; the policy still saw the public address.
func TestTartIsolatedStackRelaysPublicTCPAndRefusesHostAndLoopback(t *testing.T) {
	echo, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer echo.Close()
	var accepts sync.WaitGroup
	go func() {
		for {
			c, err := echo.Accept()
			if err != nil {
				return
			}
			accepts.Add(1)
			go func() { defer accepts.Done(); defer c.Close(); io.Copy(c, c) }()
		}
	}()
	echoPort := echo.Addr().(*net.TCPAddr).Port
	denied, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer denied.Close()
	deniedAccepts := make(chan struct{}, 8)
	go func() {
		for {
			c, err := denied.Accept()
			if err != nil {
				return
			}
			deniedAccepts <- struct{}{}
			c.Close()
		}
	}()
	deniedUDP, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer deniedUDP.Close()
	udpDatagrams := make(chan struct{}, 8)
	go func() {
		buf := make([]byte, 64)
		for {
			if _, _, err := deniedUDP.ReadFrom(buf); err != nil {
				return
			}
			udpDatagrams <- struct{}{}
		}
	}()

	var trace struct {
		sync.Mutex
		policy  []string
		sockets []string
	}
	egress := &tartEgress{
		observe: func(network string, dst netip.AddrPort, allowed bool) {
			trace.Lock()
			defer trace.Unlock()
			verdict := "denied"
			if allowed {
				verdict = "allowed"
			}
			trace.policy = append(trace.policy, network+" "+dst.String()+" "+verdict)
		},
		dialer: net.Dialer{Timeout: 5 * time.Second, ControlContext: func(_ context.Context, network, address string, c syscall.RawConn) error {
			trace.Lock()
			trace.sockets = append(trace.sockets, network+" "+address)
			trace.Unlock()
			return c.Control(func(fd uintptr) {
				// Go treats EISCONN/EALREADY from its own connect as success.
				unix.Connect(int(fd), &unix.SockaddrInet4{Port: echoPort, Addr: [4]byte{127, 0, 0, 1}})
			})
		}},
	}
	g := startTartGuestFixture(t, egress, func(context.Context, *dns.Msg) *dns.Msg { return nil })
	g.configureLease()

	public := netip.AddrPortFrom(netip.MustParseAddr("93.184.216.34"), 443)
	conn, err := g.dialTCP(public)
	if err != nil {
		t.Fatalf("public TCP from the guest: %v", err)
	}
	if _, err := conn.Write([]byte("hello through the isolated stack\n")); err != nil {
		t.Fatal(err)
	}
	line := make([]byte, 64)
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	n, err := io.ReadAtLeast(conn, line, len("hello through the isolated stack\n"))
	if err != nil || string(line[:n]) != "hello through the isolated stack\n" {
		t.Fatalf("echo through the relay: %q, %v", line[:n], err)
	}
	// Half-close from the guest ends the relay; the host side is closed.
	conn.Close()
	done := make(chan struct{})
	go func() { accepts.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the host socket outlived the guest connection")
	}

	testNet := netip.AddrPortFrom(netip.MustParseAddr("203.0.113.1"), 443)
	egress.dialer.Timeout = time.Second
	if c, err := g.dialTCP(testNet); err == nil {
		c.Close()
		t.Fatal("the guest reached a special-purpose address")
	} else {
		t.Logf("TCP to %s from the guest: %v", testNet, err)
	}
	var hostIP netip.Addr
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if p, err := netip.ParsePrefix(a.String()); err == nil && p.Addr().Is4() && !p.Addr().IsLoopback() {
			hostIP = p.Addr()
			break
		}
	}
	if hostIP.IsValid() {
		if c, err := g.dialTCP(netip.AddrPortFrom(hostIP, uint16(denied.Addr().(*net.TCPAddr).Port))); err == nil {
			c.Close()
			t.Fatal("the guest reached the Mac's own address")
		} else {
			t.Logf("TCP to the Mac's address %s from the guest: %v", hostIP, err)
		}
	}
	udpDst := netip.AddrPortFrom(netip.MustParseAddr("203.0.113.1"), 53)
	u := g.dialUDP(udpDst)
	u.Write([]byte("leak?"))
	u.Close()
	select {
	case <-deniedAccepts:
		t.Fatal("a denied TCP connection reached the loopback listener")
	case <-udpDatagrams:
		t.Fatal("a denied UDP datagram reached the loopback listener")
	case <-time.After(time.Second):
	}
	trace.Lock()
	defer trace.Unlock()
	t.Logf("policy decisions:\n  %s\nhost sockets opened:\n  %s", strings.Join(trace.policy, "\n  "), strings.Join(trace.sockets, "\n  "))
	if len(trace.sockets) != 1 || trace.sockets[0] != "tcp4 "+public.String() {
		t.Fatalf("host sockets opened: %q", trace.sockets)
	}
	// SYN retransmits repeat a denied decision; every decision but the
	// public one must be a denial, and each denied address must appear.
	want := map[string]bool{"tcp4 " + testNet.String() + " denied": false, "udp4 " + udpDst.String() + " denied": false}
	if hostIP.IsValid() {
		want["tcp4 "+netip.AddrPortFrom(hostIP, uint16(denied.Addr().(*net.TCPAddr).Port)).String()+" denied"] = false
	}
	for i, decision := range trace.policy {
		if i == 0 && decision == "tcp4 "+public.String()+" allowed" {
			continue
		}
		if _, ok := want[decision]; !ok {
			t.Fatalf("unexpected policy decision %q", decision)
		}
		want[decision] = true
	}
	for decision, seen := range want {
		if !seen {
			t.Fatalf("no policy decision %q", decision)
		}
	}
}

// Intent (README): if the stack stops, the agent fails the job. When the
// Ethernet link fails under the running stack, the stack stops and
// reports the failed link; an orderly close reports nothing. (macOS does
// not reliably wake a blocked datagram read when only the peer's end
// closes; a Tart exit is caught by the agent's wait on tart run instead.)
func TestTartIsolatedStackReportsAFailedLinkAndStopsCleanly(t *testing.T) {
	g := startTartGuestFixture(t, &tartEgress{}, func(context.Context, *dns.Msg) *dns.Msg { return nil })
	g.agentEnd.Close()
	select {
	case <-g.network.done:
	case <-time.After(5 * time.Second):
		t.Fatal("the stack did not stop after its link failed")
	}
	if g.network.err == nil || !strings.Contains(g.network.err.Error(), "receive Ethernet") {
		t.Fatalf("the stack reported %v", g.network.err)
	}
	t.Logf("after the link failed: %v", g.network.err)

	orderly := startTartGuestFixture(t, &tartEgress{}, func(context.Context, *dns.Msg) *dns.Msg { return nil })
	orderly.network.close()
	if orderly.network.err != nil {
		t.Fatalf("an orderly stop reported %v", orderly.network.err)
	}
	if _, err := orderly.link.Write(make([]byte, 64)); err == nil {
		t.Fatal("the agent's end of the link stayed open after an orderly stop")
	} else {
		t.Logf("after an orderly stop, Tart's end sees: %v", err)
	}
}

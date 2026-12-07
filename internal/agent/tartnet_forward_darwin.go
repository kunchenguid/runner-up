package agent

import (
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"time"

	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/udp"
	"gvisor.dev/gvisor/pkg/waiter"
)

// IANA IPv4 Special-Purpose Address Registry, including the globally
// reachable exceptions, plus multicast. Deny the enclosing block when a
// registry entry is a subset of another entry.
// https://www.iana.org/assignments/iana-ipv4-special-registry/
var tartDeniedIPv4 = func() []netip.Prefix {
	blocks := []string{
		"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16", "172.16.0.0/12",
		"192.0.0.0/24", "192.0.2.0/24", "192.31.196.0/24", "192.52.193.0/24", "192.88.99.0/24",
		"192.168.0.0/16", "192.175.48.0/24", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24",
		"224.0.0.0/4", "240.0.0.0/4",
	}
	prefixes := make([]netip.Prefix, 0, len(blocks))
	for _, block := range blocks {
		prefixes = append(prefixes, netip.MustParsePrefix(block))
	}
	return prefixes
}()

func allowedTartDestination(ip netip.Addr) bool {
	return allowTartIP(ip, net.InterfaceAddrs)
}

func allowTartIP(ip netip.Addr, interfaceAddrs func() ([]net.Addr, error)) bool {
	if !ip.Is4() {
		return false
	}
	for _, block := range tartDeniedIPv4 {
		if block.Contains(ip) {
			return false
		}
	}
	// Check on every new host socket, including the DNS upstream, rather
	// than assume the host's interfaces have not changed since boot.
	addrs, err := interfaceAddrs()
	if err != nil {
		return false
	}
	for _, addr := range addrs {
		prefix, err := netip.ParsePrefix(addr.String())
		if err != nil || prefix.Addr().Unmap() == ip {
			return false
		}
	}
	return true
}

func tartDestination(id stack.TransportEndpointID) (netip.AddrPort, bool) {
	ip, _ := netip.AddrFromSlice(id.LocalAddress.AsSlice())
	src, _ := netip.AddrFromSlice(id.RemoteAddress.AsSlice())
	return netip.AddrPortFrom(ip, id.LocalPort), src == tartLease && id.LocalPort != 0
}

var errTartDenied = errors.New("destination denied by isolated Tart network")

// tartEgress is the only path from the isolated stack to a host socket.
// The live test observes policy results and uses Dialer.ControlContext to
// count actual socket opens. Neither observer is enabled in the agent.
type tartEgress struct {
	dialer  net.Dialer
	observe func(string, netip.AddrPort, bool)
}

func (e *tartEgress) permits(network string, dst netip.AddrPort) bool {
	allowed := allowedTartDestination(dst.Addr())
	if e.observe != nil {
		e.observe(network, dst, allowed)
	}
	return allowed
}

func (e *tartEgress) dial(ctx context.Context, network string, dst netip.AddrPort) (net.Conn, error) {
	if !e.permits(network, dst) {
		return nil, errTartDenied
	}
	return e.dialer.DialContext(ctx, network, dst.String())
}

func forwardTartConnections(ctx context.Context, s *stack.Stack, egress *tartEgress) {
	// NewForwarder's limit covers incomplete TCP handshakes. This limit also
	// bounds the number of established sockets (and their copy goroutines).
	tcpSlots := make(chan struct{}, 128)
	s.SetTransportProtocolHandler(tcp.ProtocolNumber, tcp.NewForwarder(s, 0, 128, func(req *tcp.ForwarderRequest) {
		select {
		case tcpSlots <- struct{}{}:
			defer func() { <-tcpSlots }()
		default:
			req.Complete(false)
			return
		}
		forwardTartTCP(ctx, egress, req)
	}).HandlePacket)

	udpSlots := make(chan struct{}, 128)
	s.SetTransportProtocolHandler(udp.ProtocolNumber, func(id stack.TransportEndpointID, pkt *stack.PacketBuffer) bool {
		dst, ok := tartDestination(id)
		if !ok || !egress.permits("udp4", dst) {
			return true
		}
		select {
		case udpSlots <- struct{}{}:
		default:
			return true
		}
		var q waiter.Queue
		endpoint, tcpErr := udp.NewForwarderRequest(s, id, pkt).CreateEndpoint(&q)
		if tcpErr != nil {
			<-udpSlots
			return true
		}
		guest := gonet.NewUDPConn(&q, endpoint)
		go func() {
			defer func() { <-udpSlots }()
			defer guest.Close()
			host, err := egress.dial(ctx, "udp4", dst)
			if err != nil {
				return
			}
			defer host.Close()
			relayTartUDP(ctx, guest, host)
		}()
		return true
	})
}

func forwardTartTCP(ctx context.Context, egress *tartEgress, req *tcp.ForwarderRequest) {
	dst, ok := tartDestination(req.ID())
	if !ok {
		req.Complete(false)
		return
	}
	host, err := egress.dial(ctx, "tcp4", dst)
	if err != nil {
		req.Complete(!errors.Is(err, errTartDenied))
		return
	}
	defer host.Close()
	var q waiter.Queue
	endpoint, tcpErr := req.CreateEndpoint(&q)
	req.Complete(tcpErr != nil)
	if tcpErr != nil {
		return
	}
	guest := gonet.NewTCPConn(&q, endpoint)
	defer guest.Close()
	relayTartTCP(ctx, guest, host.(*net.TCPConn))
}

type tartHalfConn interface {
	net.Conn
	CloseWrite() error
}

func relayTartTCP(ctx context.Context, guest, host tartHalfConn) {
	closePair := func() { guest.Close(); host.Close() }
	stop := context.AfterFunc(ctx, closePair)
	defer stop()
	copyHalf := func(dst, src tartHalfConn) {
		if _, err := io.Copy(dst, src); err != nil {
			closePair()
			return
		}
		dst.CloseWrite()
	}
	done := make(chan struct{})
	go func() { copyHalf(guest, host); close(done) }()
	copyHalf(host, guest)
	<-done
}

func relayTartUDP(ctx context.Context, guest, host net.Conn) {
	closePair := func() { guest.Close(); host.Close() }
	stop := context.AfterFunc(ctx, closePair)
	defer stop()
	refresh := func() {
		deadline := time.Now().Add(time.Minute)
		guest.SetDeadline(deadline)
		host.SetDeadline(deadline)
	}
	copyDatagrams := func(dst, src net.Conn) {
		defer closePair()
		buf := make([]byte, 65535)
		for {
			n, err := src.Read(buf)
			if err != nil {
				return
			}
			refresh()
			if _, err := dst.Write(buf[:n]); err != nil {
				return
			}
		}
	}
	refresh()
	done := make(chan struct{})
	go func() { copyDatagrams(guest, host); close(done) }()
	copyDatagrams(host, guest)
	<-done
}

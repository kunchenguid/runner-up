package agent

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"sync"
	"syscall"
	"time"

	"github.com/miekg/dns"
	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/link/channel"
	"gvisor.dev/gvisor/pkg/tcpip/link/ethernet"
	"gvisor.dev/gvisor/pkg/tcpip/network/arp"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/udp"
)

const (
	tartNIC        = tcpip.NICID(1)
	tartFrameSize  = 1500 + header.EthernetMinimumSize
	tartGatewayMAC = tcpip.LinkAddress("\x02\x00\x00\x00\x7f\x01")

	// tartSocketBuffer is the send and receive buffer for both ends of the
	// Tart link. Darwin's default for a datagram socketpair is 4 KiB, which
	// holds about two frames, so a burst loses frames before the guest's TCP
	// can recover.
	tartSocketBuffer = 1 << 20
)

var (
	tartGateway = netip.MustParseAddr("192.168.127.1")
	tartLease   = netip.MustParseAddr("192.168.127.2")
)

// tartSocketPair passes exactly one endpoint to Tart. net.FileConn duplicates
// the agent's endpoint and puts it under Go's poller, so Close wakes reads.
func tartSocketPair() (net.Conn, *os.File, error) {
	// Darwin has no SOCK_CLOEXEC. Hold the exec lock while setting the flags.
	syscall.ForkLock.RLock()
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_DGRAM, 0)
	if err == nil {
		unix.CloseOnExec(fds[0])
		unix.CloseOnExec(fds[1])
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		return nil, nil, err
	}
	for _, fd := range fds {
		for _, opt := range []int{unix.SO_RCVBUF, unix.SO_SNDBUF} {
			if err := unix.SetsockoptInt(fd, unix.SOL_SOCKET, opt, tartSocketBuffer); err != nil {
				unix.Close(fds[0])
				unix.Close(fds[1])
				return nil, nil, err
			}
		}
	}
	agent := os.NewFile(uintptr(fds[0]), "Tart Ethernet (agent)")
	defer agent.Close()
	guest := os.NewFile(uintptr(fds[1]), "Tart Ethernet (guest)")
	link, err := net.FileConn(agent)
	if err != nil {
		guest.Close()
		return nil, nil, err
	}
	return link, guest, nil
}

func startTartNetwork(parent context.Context) (*tartNetwork, error) {
	link, guest, err := tartSocketPair()
	if err != nil {
		return nil, err
	}
	egress := &tartEgress{dialer: net.Dialer{Timeout: 10 * time.Second}}
	n, err := serveTartNetwork(parent, link, guest, egress, egress.resolveDNS)
	if err != nil {
		link.Close()
		guest.Close()
	}
	return n, err
}

func serveTartNetwork(parent context.Context, link net.Conn, guest *os.File, egress *tartEgress, resolve func(context.Context, *dns.Msg) *dns.Msg) (*tartNetwork, error) {
	s := stack.New(stack.Options{
		NetworkProtocols:   []stack.NetworkProtocolFactory{arp.NewProtocol, ipv4.NewProtocol},
		TransportProtocols: []stack.TransportProtocolFactory{tcp.NewProtocol, udp.NewProtocol},
	})
	frames := channel.New(256, tartFrameSize, tartGatewayMAC)
	if err := configureTartNIC(s, ethernet.New(frames)); err != nil {
		s.Destroy()
		frames.Close()
		return nil, err
	}
	ctx, cancel := context.WithCancel(parent)
	dhcp, err := listenTartDHCP(s)
	if err != nil {
		cancel()
		s.Destroy()
		frames.Close()
		return nil, err
	}
	dnsUDP, dnsTCP, err := listenTartDNS(ctx, s, resolve)
	if err != nil {
		cancel()
		dhcp.Close()
		s.Destroy()
		frames.Close()
		return nil, err
	}
	forwardTartConnections(ctx, s, egress)
	n := &tartNetwork{guest: guest, done: make(chan struct{}), stop: cancel}
	go func() {
		var wg sync.WaitGroup
		exits := make(chan error, 5)
		start := func(name string, serve func() error) {
			wg.Go(func() {
				if err := serve(); err != nil {
					exits <- fmt.Errorf("%s: %w", name, err)
				} else {
					exits <- fmt.Errorf("%s stopped", name)
				}
			})
		}
		start("receive Ethernet", func() error { return receiveTartFrames(link, frames) })
		start("send Ethernet", func() error { return sendTartFrames(ctx, link, frames) })
		start("DHCP", func() error { return serveTartDHCP(dhcp) })
		start("UDP DNS", dnsUDP.ActivateAndServe)
		start("TCP DNS", dnsTCP.ActivateAndServe)
		select {
		case <-ctx.Done():
		case err := <-exits:
			if ctx.Err() == nil {
				n.err = err
			}
		}
		cancel()
		link.Close()
		dhcp.Close()
		dnsUDP.PacketConn.Close()
		dnsTCP.Listener.Close()
		wg.Wait()
		s.Destroy()
		frames.Close()
		close(n.done)
	}()
	return n, nil
}

func configureTartNIC(s *stack.Stack, eth stack.LinkEndpoint) error {
	if err := s.CreateNIC(tartNIC, eth); err != nil {
		return errors.New(err.String())
	}
	if err := s.AddProtocolAddress(tartNIC, tcpip.ProtocolAddress{
		Protocol:          ipv4.ProtocolNumber,
		AddressWithPrefix: tcpip.AddressWithPrefix{Address: tcpip.AddrFrom4(tartGateway.As4()), PrefixLen: 24},
	}, stack.AddressProperties{}); err != nil {
		return errors.New(err.String())
	}
	// Let the transport forwarders receive packets for remote IPv4 addresses
	// and reply as those addresses. The VM is the only link peer.
	if err := s.SetPromiscuousMode(tartNIC, true); err != nil {
		return errors.New(err.String())
	}
	if err := s.SetSpoofing(tartNIC, true); err != nil {
		return errors.New(err.String())
	}
	subnet, err := tcpip.NewSubnet(tcpip.AddrFrom4([4]byte{192, 168, 127, 0}), tcpip.MaskFromBytes([]byte{255, 255, 255, 0}))
	if err != nil {
		return err
	}
	s.SetRouteTable([]tcpip.Route{{Destination: subnet, NIC: tartNIC}})
	return nil
}

func receiveTartFrames(link net.Conn, frames *channel.Endpoint) error {
	buf := make([]byte, tartFrameSize+1)
	for {
		n, err := link.Read(buf)
		if err != nil {
			return err
		}
		if n < header.EthernetMinimumSize || n > tartFrameSize {
			continue
		}
		switch header.Ethernet(buf[:n]).Type() {
		case header.ARPProtocolNumber:
			arp := header.ARP(buf[header.EthernetMinimumSize:n])
			// Promiscuous mode also makes the stack answer ARP probes
			// for unassigned addresses. In particular, do not claim the
			// guest's lease when the guest checks for a duplicate.
			if !arp.IsValid() || arp.Op() == header.ARPRequest && tcpip.AddrFrom4Slice(arp.ProtocolAddressTarget()) != tcpip.AddrFrom4(tartGateway.As4()) {
				continue
			}
		case header.IPv4ProtocolNumber:
		default:
			continue
		}
		pkt := stack.NewPacketBuffer(stack.PacketBufferOptions{Payload: buffer.MakeWithData(buf[:n])})
		frames.InjectInbound(0, pkt)
		pkt.DecRef()
	}
}

func sendTartFrames(ctx context.Context, link net.Conn, frames *channel.Endpoint) error {
	for {
		pkt := frames.ReadContext(ctx)
		if pkt == nil {
			return ctx.Err()
		}
		view := pkt.ToView()
		pkt.DecRef()
		link.SetWriteDeadline(time.Now().Add(2 * time.Second))
		_, err := link.Write(view.AsSlice())
		view.Release()
		var netErr net.Error
		if err != nil && !errors.Is(err, unix.ENOBUFS) && !(errors.As(err, &netErr) && netErr.Timeout()) {
			return err
		}
	}
}

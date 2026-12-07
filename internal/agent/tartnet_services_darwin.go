package agent

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"slices"
	"time"

	"github.com/insomniacslk/dhcp/dhcpv4"
	"github.com/miekg/dns"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/udp"
	"gvisor.dev/gvisor/pkg/waiter"
)

func listenTartDHCP(s *stack.Stack) (*gonet.UDPConn, error) {
	var q waiter.Queue
	ep, err := s.NewEndpoint(udp.ProtocolNumber, ipv4.ProtocolNumber, &q)
	if err != nil {
		return nil, errors.New(err.String())
	}
	ep.SocketOptions().SetBroadcast(true)
	if err := ep.Bind(tcpip.FullAddress{NIC: tartNIC, Port: 67}); err != nil {
		ep.Close()
		return nil, errors.New(err.String())
	}
	return gonet.NewUDPConn(&q, ep), nil
}

// Only one VM is on the link, so the DHCP service always offers one lease.
func serveTartDHCP(conn *gonet.UDPConn) error {
	buf := make([]byte, 1500)
	gateway, lease := net.IP(tartGateway.AsSlice()), net.IP(tartLease.AsSlice())
	broadcast := &net.UDPAddr{IP: net.IPv4bcast, Port: 68}
	for {
		n, peer, err := conn.ReadFrom(buf)
		if err != nil {
			return err
		}
		if peer.(*net.UDPAddr).Port != 68 {
			continue
		}
		req, err := dhcpv4.FromBytes(buf[:n])
		if err != nil || req.OpCode != dhcpv4.OpcodeBootRequest {
			continue
		}
		var kind dhcpv4.MessageType
		switch req.MessageType() {
		case dhcpv4.MessageTypeDiscover:
			kind = dhcpv4.MessageTypeOffer
		case dhcpv4.MessageTypeRequest:
			if id := req.ServerIdentifier(); id != nil && !id.Equal(gateway) {
				continue
			}
			wanted := req.RequestedIPAddress()
			if wanted == nil {
				wanted = req.ClientIPAddr
			}
			if lease.Equal(wanted) {
				kind = dhcpv4.MessageTypeAck
			} else {
				kind = dhcpv4.MessageTypeNak
			}
		default:
			continue
		}
		reply, err := dhcpv4.NewReplyFromRequest(req, dhcpv4.WithMessageType(kind))
		if err != nil {
			continue
		}
		reply.UpdateOption(dhcpv4.OptServerIdentifier(gateway))
		if kind != dhcpv4.MessageTypeNak {
			reply.YourIPAddr = lease
			reply.UpdateOption(dhcpv4.OptIPAddressLeaseTime(time.Hour))
			reply.UpdateOption(dhcpv4.OptSubnetMask(net.CIDRMask(24, 32)))
			reply.UpdateOption(dhcpv4.OptRouter(gateway))
			reply.UpdateOption(dhcpv4.OptDNS(gateway))
		}
		// No ARP resolution is needed before the VM configures the lease.
		conn.WriteTo(reply.ToBytes(), broadcast)
	}
}

var tartDNSUpstream = netip.MustParseAddrPort("1.1.1.1:53")

func (e *tartEgress) resolveDNS(ctx context.Context, query *dns.Msg) *dns.Msg {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	conn, err := e.dial(ctx, "tcp4", tartDNSUpstream)
	if err != nil {
		return nil
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	client := dns.Client{Timeout: 5 * time.Second}
	response, _, err := client.ExchangeWithConnContext(ctx, query, &dns.Conn{Conn: conn})
	if err != nil {
		return nil
	}
	return response
}

func listenTartDNS(ctx context.Context, s *stack.Stack, resolve func(context.Context, *dns.Msg) *dns.Msg) (*dns.Server, *dns.Server, error) {
	addr := tcpip.FullAddress{NIC: tartNIC, Addr: tcpip.AddrFrom4(tartGateway.As4()), Port: 53}
	packet, err := gonet.DialUDP(s, &addr, nil, ipv4.ProtocolNumber)
	if err != nil {
		return nil, nil, err
	}
	listener, err := gonet.ListenTCP(s, addr, ipv4.ProtocolNumber)
	if err != nil {
		packet.Close()
		return nil, nil, err
	}
	sem := make(chan struct{}, 32)
	handler := dns.HandlerFunc(func(w dns.ResponseWriter, req *dns.Msg) {
		select {
		case sem <- struct{}{}:
			defer func() { <-sem }()
		default:
			return
		}
		// Send only the question and recursion flag, not guest-provided
		// additional records (including EDNS client subnet or cookies).
		up := &dns.Msg{MsgHdr: dns.MsgHdr{Id: dns.Id(), RecursionDesired: true}, Question: req.Question}
		response := resolve(ctx, up)
		if response == nil {
			response = new(dns.Msg).SetRcode(req, dns.RcodeServerFailure)
		}
		response.Id = req.Id
		filterTartDNS(response, allowedTartDestination)
		if w.LocalAddr().Network() == "udp" {
			size := 512
			if opt := req.IsEdns0(); opt != nil {
				size = min(1232, max(size, int(opt.UDPSize())))
			}
			response.Truncate(size)
		}
		w.WriteMsg(response)
	})
	return &dns.Server{PacketConn: packet, Handler: handler, UDPSize: 1232},
		&dns.Server{Listener: listener, Handler: handler, IdleTimeout: func() time.Duration { return 5 * time.Second }}, nil
}

func filterTartDNS(msg *dns.Msg, allowed func(netip.Addr) bool) {
	changed := false
	sections := []*[]dns.RR{&msg.Answer, &msg.Ns, &msg.Extra}
	for _, section := range sections {
		*section = slices.DeleteFunc(*section, func(rr dns.RR) bool {
			switch r := rr.(type) {
			case *dns.A:
				ip, ok := netip.AddrFromSlice(r.A)
				if ok && allowed(ip.Unmap()) {
					return false
				}
			case *dns.AAAA:
			case *dns.SVCB:
				return filterTartDNSHints(r.Value, allowed, &changed)
			case *dns.HTTPS:
				return filterTartDNSHints(r.Value, allowed, &changed)
			default:
				return false
			}
			changed = true
			return true
		})
	}
	if changed {
		msg.AuthenticatedData = false
		for _, section := range sections {
			*section = slices.DeleteFunc(*section, func(rr dns.RR) bool { return rr.Header().Rrtype == dns.TypeRRSIG })
		}
	}
}

// Drop the entire record if a hint is denied, rather than rewrite a signed
// service record or leave a mandatory parameter absent.
func filterTartDNSHints(values []dns.SVCBKeyValue, allowed func(netip.Addr) bool, changed *bool) bool {
	for _, value := range values {
		switch hint := value.(type) {
		case *dns.SVCBIPv6Hint:
			*changed = true
			return true
		case *dns.SVCBIPv4Hint:
			for _, ip := range hint.Hint {
				if addr, ok := netip.AddrFromSlice(ip); !ok || !allowed(addr.Unmap()) {
					*changed = true
					return true
				}
			}
		}
	}
	return false
}

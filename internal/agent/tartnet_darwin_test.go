package agent

import (
	"encoding/binary"
	"errors"
	"net"
	"net/netip"
	"syscall"
	"testing"

	"github.com/miekg/dns"
	"golang.org/x/sys/unix"
)

// Intent: both ends of the real Tart socketpair, the agent's and the one given
// to Tart, queue at least tartSocketBuffer bytes in each direction. Darwin's
// 4 KiB default holds two frames, so a TCP burst would otherwise lose frames.
// This reads the options back from the real descriptors and sends no network
// traffic.
func TestTartSocketPairBuffers(t *testing.T) {
	link, guest, err := tartSocketPair()
	if err != nil {
		t.Fatal(err)
	}
	defer link.Close()
	defer guest.Close()
	agentRaw, err := link.(syscall.Conn).SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	guestRaw, err := guest.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	for name, raw := range map[string]syscall.RawConn{"agent": agentRaw, "guest": guestRaw} {
		for _, opt := range []struct {
			name string
			id   int
		}{{"SO_RCVBUF", unix.SO_RCVBUF}, {"SO_SNDBUF", unix.SO_SNDBUF}} {
			var got int
			var optErr error
			if err := raw.Control(func(fd uintptr) {
				got, optErr = unix.GetsockoptInt(int(fd), unix.SOL_SOCKET, opt.id)
			}); err != nil {
				t.Fatal(err)
			}
			if optErr != nil {
				t.Fatalf("%s %s: %v", name, opt.name, optErr)
			}
			t.Logf("%s %s = %d", name, opt.name, got)
			if got < tartSocketBuffer {
				t.Errorf("%s %s = %d, want at least %d", name, opt.name, got, tartSocketBuffer)
			}
		}
	}
}

// Intent: even a globally allocated IPv4 address is denied if the Mac owns
// it or IANA lists it as special-purpose. Missing interface data fails shut.
func TestTartNetworkDestinationPolicy(t *testing.T) {
	interfaces := func() ([]net.Addr, error) {
		return []net.Addr{&net.IPNet{IP: net.IP{8, 8, 8, 9}, Mask: net.CIDRMask(24, 32)}}, nil
	}
	// Independently enumerate the 26 prefixes in IANA's registry, including
	// singleton exceptions and prefixes covered by broader denies. Include
	// multicast because it abuts the reserved range. These are policy-only
	// checks: no test connects to a registry or adjacent address.
	for _, tc := range []struct {
		prefix        string
		before, after bool
	}{
		{"0.0.0.0/8", false, true},
		{"0.0.0.0/32", false, false},
		{"10.0.0.0/8", true, true},
		{"100.64.0.0/10", true, true},
		{"127.0.0.0/8", true, true},
		{"169.254.0.0/16", true, true},
		{"172.16.0.0/12", true, true},
		{"192.0.0.0/24", true, true},
		{"192.0.0.0/29", true, false},
		{"192.0.0.8/32", false, false},
		{"192.0.0.9/32", false, false},
		{"192.0.0.10/32", false, false},
		{"192.0.0.170/32", false, false},
		{"192.0.0.171/32", false, false},
		{"192.0.2.0/24", true, true},
		{"192.31.196.0/24", true, true},
		{"192.52.193.0/24", true, true},
		{"192.88.99.0/24", true, true},
		{"192.88.99.2/32", false, false},
		{"192.168.0.0/16", true, true},
		{"192.175.48.0/24", true, true},
		{"198.18.0.0/15", true, true},
		{"198.51.100.0/24", true, true},
		{"203.0.113.0/24", true, true},
		{"224.0.0.0/4", true, false},
		{"240.0.0.0/4", false, false},
		{"255.255.255.255/32", false, false},
	} {
		t.Run(tc.prefix, func(t *testing.T) {
			p := netip.MustParsePrefix(tc.prefix)
			first := p.Addr()
			end := first.As4()
			binary.BigEndian.PutUint32(end[:], binary.BigEndian.Uint32(end[:])|(^uint32(0)>>p.Bits()))
			last := netip.AddrFrom4(end)
			for _, probe := range []struct {
				ip   netip.Addr
				want bool
			}{{first, false}, {last, false}, {first.Prev(), tc.before}, {last.Next(), tc.after}} {
				if probe.ip.IsValid() && allowTartIP(probe.ip, interfaces) != probe.want {
					t.Errorf("%s: allowed = %t, want %t", probe.ip, !probe.want, probe.want)
				}
			}
		})
	}
	for _, ip := range []string{"8.8.8.9", "::ffff:8.8.8.8", "::ffff:192.168.1.1", "2606:4700::1111"} {
		if allowTartIP(netip.MustParseAddr(ip), interfaces) {
			t.Errorf("allowed %s", ip)
		}
	}
	public := netip.MustParseAddr("8.8.8.8")
	if !allowTartIP(public, interfaces) {
		t.Errorf("denied public neighbor %s", public)
	}
	if allowTartIP(public, func() ([]net.Addr, error) { return nil, errors.New("failed to list interfaces") }) {
		t.Error("allowed traffic without interface data")
	}
}

// Intent: the virtual DNS server returns public addresses, but cannot hand
// the job a private or IPv6 address even in glue or service hints.
func TestTartNetworkFiltersDNSAddresses(t *testing.T) {
	rr := func(text string) dns.RR {
		t.Helper()
		record, err := dns.NewRR(text)
		if err != nil {
			t.Fatal(err)
		}
		return record
	}
	msg := &dns.Msg{
		MsgHdr: dns.MsgHdr{AuthenticatedData: true},
		Answer: []dns.RR{
			rr("alias.test. 60 IN CNAME origin.test."),
			rr("origin.test. 60 IN A 10.0.0.2"),
			rr("origin.test. 60 IN A 8.8.8.8"),
		},
		Ns: []dns.RR{rr("origin.test. 60 IN SVCB 1 . ipv4hint=127.0.0.1"), rr("origin.test. 60 IN A 8.8.8.9")},
		Extra: []dns.RR{
			rr("origin.test. 60 IN AAAA 2606:4700::1111"),
			rr("origin.test. 60 IN HTTPS 1 . ipv6hint=2606:4700::1111"),
			rr("origin.test. 60 IN HTTPS 1 . ipv4hint=8.8.8.8"),
		},
	}
	filterTartDNS(msg, func(ip netip.Addr) bool {
		return allowTartIP(ip, func() ([]net.Addr, error) {
			return []net.Addr{&net.IPNet{IP: net.IP{8, 8, 8, 9}, Mask: net.CIDRMask(24, 32)}}, nil
		})
	})
	if msg.AuthenticatedData || len(msg.Answer) != 2 || msg.Answer[0].Header().Rrtype != dns.TypeCNAME ||
		msg.Answer[1].(*dns.A).A.String() != "8.8.8.8" || len(msg.Ns) != 0 || len(msg.Extra) != 1 ||
		msg.Extra[0].(*dns.HTTPS).Value[0].String() != "8.8.8.8" {
		t.Fatalf("filtered DNS response: %s", msg)
	}
}

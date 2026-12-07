package agent

import (
	"errors"
	"net"
	"net/netip"
	"testing"

	"github.com/miekg/dns"
)

// Intent: even a globally allocated IPv4 address is denied if the Mac owns
// it or IANA lists it as special-purpose. Missing interface data fails shut.
func TestTartNetworkDestinationPolicy(t *testing.T) {
	interfaces := func() ([]net.Addr, error) {
		return []net.Addr{&net.IPNet{IP: net.IP{8, 8, 8, 9}, Mask: net.CIDRMask(24, 32)}}, nil
	}
	for _, ip := range []string{
		"0.1.2.3", "10.1.2.3", "100.64.0.1", "127.0.0.1", "169.254.1.1", "172.31.2.3", "192.0.0.9", "192.0.2.1",
		"192.31.196.1", "192.52.193.1", "192.88.99.1", "192.168.127.1", "192.175.48.1", "198.19.0.1", "198.51.100.1",
		"203.0.113.1", "224.0.0.1", "240.0.0.1", "255.255.255.255", "8.8.8.9", "::ffff:8.8.8.8", "2606:4700::1111",
	} {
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
		Ns: []dns.RR{rr("origin.test. 60 IN SVCB 1 . ipv4hint=127.0.0.1")},
		Extra: []dns.RR{
			rr("origin.test. 60 IN AAAA 2606:4700::1111"),
			rr("origin.test. 60 IN HTTPS 1 . ipv6hint=2606:4700::1111"),
			rr("origin.test. 60 IN HTTPS 1 . ipv4hint=8.8.8.8"),
		},
	}
	filterTartDNS(msg, func(ip netip.Addr) bool {
		return allowTartIP(ip, func() ([]net.Addr, error) { return nil, nil })
	})
	if msg.AuthenticatedData || len(msg.Answer) != 2 || msg.Answer[0].Header().Rrtype != dns.TypeCNAME ||
		msg.Answer[1].(*dns.A).A.String() != "8.8.8.8" || len(msg.Ns) != 0 || len(msg.Extra) != 1 ||
		msg.Extra[0].(*dns.HTTPS).Value[0].String() != "8.8.8.8" {
		t.Fatalf("filtered DNS response: %s", msg)
	}
}

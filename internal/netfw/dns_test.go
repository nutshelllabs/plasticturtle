package netfw

import (
	"net/netip"
	"strings"
	"testing"

	"golang.org/x/net/dns/dnsmessage"
)

// These tests cover the DNS channel: queries go only to the host resolver over
// UDP, denied names are answered in the shim, and only the resolver's answers
// pin. The first two would have passed traffic on the pre-hardening filter.

var evilIP = netip.MustParseAddr("203.0.113.66")

// A TCP stream to :53 is a two-way channel to any host; it must not pass
// regardless of destination.
func TestFilterDropsTCPDNSAnywhere(t *testing.T) {
	f, _, _ := newTestFilter(t, "github.com")
	learnInfra(t, f)
	for _, dst := range []netip.Addr{evilIP, gwIP} {
		syn := tcpFrame(guestMAC, gwMAC, guestIP, dst, 40000, dnsPort)
		if v := f.EgressFromGuest(syn); v.Action != Drop {
			t.Fatalf("TCP SYN to %s:53 = %v, want Drop", dst, v.Action)
		}
		ack := tcpAckFrame(guestMAC, gwMAC, guestIP, dst, 40000, dnsPort)
		if v := f.EgressFromGuest(ack); v.Action != Drop {
			t.Fatalf("TCP ACK to %s:53 = %v, want Drop", dst, v.Action)
		}
	}
}

// A foreign resolver's answer for an allowed name must not pin its address: the
// resolver chose the address, so pinning it would open any host on any port.
func TestFilterForeignResolverAnswerPinsNothing(t *testing.T) {
	f, _, _ := newTestFilter(t, "github.com")
	learnInfra(t, f)
	target := netip.MustParseAddr("198.51.100.7")
	resp := udpFrame(gwMAC, guestMAC, evilIP, guestIP, dnsPort, 34000,
		dnsResponseA(t, 9, "github.com", []arec{{ip: target, ttl: 300}}))
	if v := f.IngressToGuest(resp); v.Action != Drop {
		t.Fatalf("foreign resolver answer = %v, want Drop", v.Action)
	}
	if f.pinned(target) {
		t.Fatal("foreign resolver's answer pinned its address")
	}
	syn := tcpFrame(guestMAC, gwMAC, guestIP, target, 40000, 443)
	if v := f.EgressFromGuest(syn); v.Action != Drop {
		t.Fatalf("TCP to foreign-resolved address = %v, want Drop", v.Action)
	}
}

// Before DHCP names the resolver, and to any address it did not name, a UDP
// query has nowhere legitimate to go.
func TestFilterDropsUDPDNSToNonInfra(t *testing.T) {
	f, _, _ := newTestFilter(t, "github.com")
	q := udpFrame(guestMAC, gwMAC, guestIP, gwIP, 34000, dnsPort, dnsQuery(t, 1, "github.com"))
	if v := f.EgressFromGuest(q); v.Action != Drop {
		t.Fatalf("query before infra is known = %v, want Drop", v.Action)
	}
	learnInfra(t, f)
	q = udpFrame(guestMAC, gwMAC, guestIP, evilIP, 34000, dnsPort, dnsQuery(t, 1, "github.com"))
	if v := f.EgressFromGuest(q); v.Action != Drop {
		t.Fatalf("query to foreign resolver = %v, want Drop", v.Action)
	}
}

// A denied name is answered by the shim itself: the query never leaves, and
// the guest gets a well-formed NXDOMAIN addressed as if from the resolver.
func TestFilterAnswersDeniedQueryLocally(t *testing.T) {
	f, _, denials := newTestFilter(t, "github.com")
	learnInfra(t, f)
	q := udpFrame(guestMAC, gwMAC, guestIP, gwIP, 34000, dnsPort, dnsQuery(t, 42, "exfil.evil.com"))

	v := f.EgressFromGuest(q)
	if v.Action != Reply {
		t.Fatalf("denied query = %v, want Reply", v.Action)
	}
	if len(*denials) == 0 {
		t.Fatal("a denied query should report a denial")
	}
	out := v.ReplacementFrame
	assertChecksums(t, out)
	if [6]byte(out[0:6]) != guestMAC || [6]byte(out[6:12]) != gwMAC {
		t.Fatalf("reply MACs dst=%x src=%x, want guest<-gateway", out[0:6], out[6:12])
	}
	rv, ok := parseIPv4(out)
	if !ok {
		t.Fatal("reply not parseable IPv4")
	}
	if rv.src != gwIP || rv.dst != guestIP {
		t.Fatalf("reply addrs %s->%s, want %s->%s", rv.src, rv.dst, gwIP, guestIP)
	}
	sp, dp, _ := rv.l4Ports()
	if sp != dnsPort || dp != 34000 {
		t.Fatalf("reply ports %d->%d, want 53->34000", sp, dp)
	}
	payload, ok := rv.udpPayload()
	if !ok {
		t.Fatal("reply has no UDP payload")
	}
	var p dnsmessage.Parser
	hdr, err := p.Start(payload)
	if err != nil {
		t.Fatalf("reply DNS unparseable: %v", err)
	}
	if !hdr.Response || hdr.RCode != dnsmessage.RCodeNameError || hdr.ID != 42 {
		t.Fatalf("reply header %+v, want NXDOMAIN response id 42", hdr)
	}
	question, err := p.Question()
	if err != nil {
		t.Fatalf("reply has no question: %v", err)
	}
	if got := trimDot(question.Name.String()); got != "exfil.evil.com" {
		t.Fatalf("reply question = %q", got)
	}
}

// Anything to :53 that is not one plain question is dropped, so the checked
// name is the only name that leaves.
func TestFilterDropsMalformedDNSEgress(t *testing.T) {
	f, _, _ := newTestFilter(t, "github.com")
	learnInfra(t, f)

	twoQ, err := (&dnsmessage.Message{
		Header: dnsmessage.Header{ID: 5},
		Questions: []dnsmessage.Question{
			{Name: dnsmessage.MustNewName("github.com."), Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET},
			{Name: dnsmessage.MustNewName("exfil.evil.com."), Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET},
		},
	}).Pack()
	if err != nil {
		t.Fatal(err)
	}
	update, err := (&dnsmessage.Message{
		Header: dnsmessage.Header{ID: 5, OpCode: 5},
		Questions: []dnsmessage.Question{
			{Name: dnsmessage.MustNewName("github.com."), Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET},
		},
	}).Pack()
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string][]byte{
		"non-query opcode": update,
		"garbage":          []byte("not a dns message"),
		"response bit":     dnsResponseA(t, 5, "github.com", nil),
		"two questions":    twoQ,
		"truncated":        func() []byte { b := dnsQuery(t, 5, "github.com"); return b[:12] }(),
	}
	for name, payload := range cases {
		q := udpFrame(guestMAC, gwMAC, guestIP, gwIP, 34000, dnsPort, payload)
		if v := f.EgressFromGuest(q); v.Action != Drop {
			t.Errorf("%s: :53 egress = %v, want Drop", name, v.Action)
		}
	}
}

// From the resolver's :53, only a parseable UDP DNS response is accepted.
func TestFilterDropsNonDNSFromResolverPort(t *testing.T) {
	f, _, _ := newTestFilter(t, "github.com")
	learnInfra(t, f)
	tcp := tcpAckFrame(gwMAC, guestMAC, gwIP, guestIP, dnsPort, 34000)
	if v := f.IngressToGuest(tcp); v.Action != Drop {
		t.Fatalf("TCP from resolver :53 = %v, want Drop", v.Action)
	}
	junk := udpFrame(gwMAC, guestMAC, gwIP, guestIP, dnsPort, 34000, []byte("junk"))
	if v := f.IngressToGuest(junk); v.Action != Drop {
		t.Fatalf("unparseable UDP from resolver :53 = %v, want Drop", v.Action)
	}
	query := udpFrame(gwMAC, guestMAC, gwIP, guestIP, dnsPort, 34000, dnsQuery(t, 1, "github.com"))
	if v := f.IngressToGuest(query); v.Action != Drop {
		t.Fatalf("query (not response) from resolver :53 = %v, want Drop", v.Action)
	}
}

// A guest chooses the bytes of the names it asks about, and a denial becomes a
// line of a log a person tails, so the name must not reach it raw.
func TestFilterQuotesDeniedNameInReason(t *testing.T) {
	f, _, denials := newTestFilter(t, "github.com")
	learnInfra(t, f)
	q := udpFrame(guestMAC, gwMAC, guestIP, gwIP, 34000, dnsPort, dnsQuery(t, 7, "evil\nFAKE LINE.example.com"))
	if v := f.EgressFromGuest(q); v.Action != Reply {
		t.Fatalf("denied query = %v, want Reply", v.Action)
	}
	if len(*denials) == 0 {
		t.Fatal("a denied query should report a denial")
	}
	for _, d := range *denials {
		if strings.Contains(d, "\n") {
			t.Fatalf("denial carries a raw newline: %q", d)
		}
	}
}

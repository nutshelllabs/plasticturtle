package netfw

import (
	"net/netip"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// newTestFilter builds a filter with a controllable clock and a deny-reason
// capture.
func newTestFilter(t *testing.T, allow ...string) (*Filter, *time.Time, *[]string) {
	t.Helper()
	now := time.Unix(1_700_000_000, 0)
	var denials []string
	f := New(Config{
		Allow:  allow,
		Now:    func() time.Time { return now },
		OnDeny: func(r string) { denials = append(denials, r) },
	})
	return f, &now, &denials
}

// learnInfra feeds f the DHCP ACK that names the gateway as router, DNS server
// and server identifier — what a guest sees at boot — so the gateway is infra.
func learnInfra(t *testing.T, f *Filter) {
	t.Helper()
	ack := udpFrame(gwMAC, guestMAC, gwIP, guestIP, 67, 68, dhcpAckPayload(gwIP, gwIP, gwIP))
	if v := f.IngressToGuest(ack); v.Action != Pass {
		t.Fatalf("DHCP ACK ingress = %v, want Pass", v.Action)
	}
}

func TestFilterPinsAllowedDNSThenPermitsTCP(t *testing.T) {
	f, _, _ := newTestFilter(t, "github.com")
	learnInfra(t, f)
	serverIP := netip.MustParseAddr("140.82.113.4")

	// Guest asks for github.com — outbound query passes.
	q := udpFrame(guestMAC, gwMAC, guestIP, gwIP, 34000, dnsPort, dnsQuery(t, 1, "github.com"))
	if v := f.EgressFromGuest(q); v.Action != Pass {
		t.Fatalf("DNS query egress = %v, want Pass", v.Action)
	}

	// Before any answer, TCP to the server is blocked.
	syn := tcpFrame(guestMAC, gwMAC, guestIP, serverIP, 40000, 443)
	if v := f.EgressFromGuest(syn); v.Action != Drop {
		t.Fatalf("pre-resolution TCP = %v, want Drop", v.Action)
	}

	// Response for github.com pins the server IP.
	resp := udpFrame(gwMAC, guestMAC, gwIP, guestIP, dnsPort, 34000,
		dnsResponseA(t, 1, "github.com", []arec{{ip: serverIP, ttl: 300}}))
	if v := f.IngressToGuest(resp); v.Action != Pass {
		t.Fatalf("allowed DNS response = %v, want Pass", v.Action)
	}
	if !f.pinned(serverIP) {
		t.Fatal("server IP should be pinned after allowed response")
	}

	// Now the same TCP SYN is permitted, and its return traffic too.
	if v := f.EgressFromGuest(syn); v.Action != Pass {
		t.Fatalf("post-resolution TCP egress = %v, want Pass", v.Action)
	}
	synack := tcpFrame(gwMAC, guestMAC, serverIP, guestIP, 443, 40000)
	if v := f.IngressToGuest(synack); v.Action != Pass {
		t.Fatalf("return traffic from pinned server = %v, want Pass", v.Action)
	}
}

func TestFilterRewritesDisallowedDNSToNXDOMAIN(t *testing.T) {
	f, _, denials := newTestFilter(t, "github.com")
	learnInfra(t, f)
	badIP := netip.MustParseAddr("203.0.113.9")
	resp := udpFrame(gwMAC, guestMAC, gwIP, guestIP, dnsPort, 34000,
		dnsResponseA(t, 7, "tracker.evil.com", []arec{{ip: badIP, ttl: 300}}))

	v := f.IngressToGuest(resp)
	if v.Action != Replace {
		t.Fatalf("disallowed DNS = %v, want Replace", v.Action)
	}
	if f.pinned(badIP) {
		t.Fatal("disallowed answer must not pin its IP")
	}
	// The replacement must be a well-formed NXDOMAIN for the same question.
	rv, ok := parseIPv4(v.ReplacementFrame)
	if !ok {
		t.Fatal("replacement frame is not parseable IPv4")
	}
	payload, ok := rv.udpPayload()
	if !ok {
		t.Fatal("replacement has no UDP payload")
	}
	var p dnsmessage.Parser
	hdr, err := p.Start(payload)
	if err != nil {
		t.Fatalf("replacement DNS unparseable: %v", err)
	}
	if hdr.RCode != dnsmessage.RCodeNameError {
		t.Fatalf("replacement RCode = %v, want NXDOMAIN", hdr.RCode)
	}
	if hdr.ID != 7 {
		t.Fatalf("replacement ID = %d, want 7 (echo request)", hdr.ID)
	}
	q, err := p.Question()
	if err != nil {
		t.Fatalf("replacement has no question: %v", err)
	}
	if got := trimDot(q.Name.String()); got != "tracker.evil.com" {
		t.Fatalf("replacement question = %q, want tracker.evil.com", got)
	}
	if len(*denials) == 0 {
		t.Fatal("a disallowed DNS response should have reported a denial")
	}
}

func TestFilterChecksumsAreValid(t *testing.T) {
	f, _, _ := newTestFilter(t, "github.com")
	learnInfra(t, f)
	resp := udpFrame(gwMAC, guestMAC, gwIP, guestIP, dnsPort, 34000,
		dnsResponseA(t, 7, "tracker.evil.com", nil))
	v := f.IngressToGuest(resp)
	if v.Action != Replace {
		t.Fatalf("want Replace, got %v", v.Action)
	}
	assertChecksums(t, v.ReplacementFrame)
}

// assertChecksums fails unless frame's IPv4 header and UDP checksums verify.
func assertChecksums(t *testing.T, frame []byte) {
	t.Helper()
	rv, ok := parseIPv4(frame)
	if !ok {
		t.Fatal("frame not parseable")
	}
	// IPv4 header checksum over the header must be zero (valid).
	ip := frame[ethHeaderLen:]
	if s := onesComplementSum(ip[:rv.ihl]); s != 0 {
		t.Fatalf("IPv4 header checksum invalid: residual %#04x", s)
	}
	// UDP checksum over pseudo-header + UDP must be zero.
	udp := frame[rv.l4:]
	var pseudo [12]byte
	copy(pseudo[0:4], ip[12:16])
	copy(pseudo[4:8], ip[16:20])
	pseudo[9] = protoUDP
	udpLen := len(udp)
	pseudo[10] = byte(udpLen >> 8)
	pseudo[11] = byte(udpLen)
	if s := onesComplementSum(pseudo[:], udp); s != 0 {
		t.Fatalf("UDP checksum invalid: residual %#04x", s)
	}
}

func TestFilterDropsIPv6AndUnknown(t *testing.T) {
	f, _, _ := newTestFilter(t, "github.com")
	// Minimal IPv6 ethernet frame.
	v6 := make([]byte, ethHeaderLen+40)
	v6[12], v6[13] = 0x86, 0xDD
	if v := f.EgressFromGuest(v6); v.Action != Drop {
		t.Fatalf("IPv6 egress = %v, want Drop", v.Action)
	}
	if v := f.IngressToGuest(v6); v.Action != Drop {
		t.Fatalf("IPv6 ingress = %v, want Drop", v.Action)
	}
}

func TestFilterPassesARPAndDHCP(t *testing.T) {
	f, _, _ := newTestFilter(t)
	arp := make([]byte, ethHeaderLen+28)
	arp[12], arp[13] = 0x08, 0x06
	if v := f.EgressFromGuest(arp); v.Action != Pass {
		t.Fatalf("ARP egress = %v, want Pass", v.Action)
	}
	// DHCP DISCOVER: UDP 68 -> 67 to broadcast.
	bcast := netip.MustParseAddr("255.255.255.255")
	dhcp := udpFrame(guestMAC, gwMAC, netip.IPv4Unspecified(), bcast, 68, 67, []byte("boot"))
	if v := f.EgressFromGuest(dhcp); v.Action != Pass {
		t.Fatalf("DHCP egress = %v, want Pass", v.Action)
	}
}

func TestFilterPinExpiresThenReblocks(t *testing.T) {
	f, now, _ := newTestFilter(t, "github.com")
	learnInfra(t, f)
	serverIP := netip.MustParseAddr("140.82.113.4")
	resp := udpFrame(gwMAC, guestMAC, gwIP, guestIP, dnsPort, 34000,
		dnsResponseA(t, 1, "github.com", []arec{{ip: serverIP, ttl: 60}}))
	f.IngressToGuest(resp)

	syn := tcpFrame(guestMAC, gwMAC, guestIP, serverIP, 40000, 443)
	if v := f.EgressFromGuest(syn); v.Action != Pass {
		t.Fatal("should pass while pinned")
	}
	*now = now.Add(61 * time.Second) // past the pin (ttl 60 within [30s,10m])
	if v := f.EgressFromGuest(syn); v.Action != Drop {
		t.Fatalf("post-expiry TCP = %v, want Drop", v.Action)
	}
}

func TestClampTTL(t *testing.T) {
	cases := []struct {
		ttl  uint32
		want time.Duration
	}{
		{0, minPinTTL},
		{5, minPinTTL},
		{300, 300 * time.Second},
		{100000, maxPinTTL},
	}
	for _, c := range cases {
		if got := clampTTL(c.ttl); got != c.want {
			t.Errorf("clampTTL(%d) = %v, want %v", c.ttl, got, c.want)
		}
	}
}

func TestFilterAllowsHostControlTrafficAfterDHCP(t *testing.T) {
	f, _, _ := newTestFilter(t, "github.com")

	// Before any DHCP reply the host is unknown: its SSH probe is dropped.
	probe := tcpFrame(gwMAC, guestMAC, gwIP, guestIP, 51000, 22)
	if v := f.IngressToGuest(probe); v.Action != Drop {
		t.Fatalf("pre-DHCP host SSH probe = %v, want Drop", v.Action)
	}

	// The DHCP ACK names the gateway as router/DNS/server; it passes and is
	// snooped.
	ack := udpFrame(gwMAC, guestMAC, gwIP, guestIP, 67, 68, dhcpAckPayload(gwIP, gwIP, gwIP))
	if v := f.IngressToGuest(ack); v.Action != Pass {
		t.Fatalf("DHCP ACK ingress = %v, want Pass", v.Action)
	}

	// Now the host's SSH probe reaches the guest, and the guest's replies
	// (ACK-bearing segments) flow back.
	if v := f.IngressToGuest(probe); v.Action != Pass {
		t.Fatalf("post-DHCP host SSH probe = %v, want Pass", v.Action)
	}
	synack := tcpAckFrame(guestMAC, gwMAC, guestIP, gwIP, 22, 51000)
	if v := f.EgressFromGuest(synack); v.Action != Pass {
		t.Fatalf("guest SSH reply to host = %v, want Pass", v.Action)
	}

	// A guest-initiated connection to the host is still refused.
	syn := tcpFrame(guestMAC, gwMAC, guestIP, gwIP, 40000, 8080)
	if v := f.EgressFromGuest(syn); v.Action != Drop {
		t.Fatalf("guest-initiated SYN to host = %v, want Drop", v.Action)
	}
}

func TestFilterInfraOutranksDNSPins(t *testing.T) {
	// An allowed name resolving to the gateway (DNS rebinding toward the host)
	// must not grant the guest a connection to host services.
	f, _, _ := newTestFilter(t, "github.com")
	ack := udpFrame(gwMAC, guestMAC, gwIP, guestIP, 67, 68, dhcpAckPayload(gwIP, gwIP, gwIP))
	if v := f.IngressToGuest(ack); v.Action != Pass {
		t.Fatalf("DHCP ACK ingress = %v, want Pass", v.Action)
	}
	resp := udpFrame(gwMAC, guestMAC, gwIP, guestIP, dnsPort, 34000,
		dnsResponseA(t, 3, "github.com", []arec{{ip: gwIP, ttl: 300}}))
	if v := f.IngressToGuest(resp); v.Action != Pass {
		t.Fatalf("rebinding DNS response = %v, want Pass", v.Action)
	}
	syn := tcpFrame(guestMAC, gwMAC, guestIP, gwIP, 40000, 8080)
	if v := f.EgressFromGuest(syn); v.Action != Drop {
		t.Fatalf("SYN to host pinned via rebinding = %v, want Drop", v.Action)
	}
}

func TestFilterEgressDHCPOnlyToBroadcastOrInfra(t *testing.T) {
	f, _, denials := newTestFilter(t)
	evil := netip.MustParseAddr("203.0.113.50")

	// Unicast "DHCP" to an arbitrary host would open a NAT mapping whose forged
	// reply could poison the infra set; it is dropped.
	leak := udpFrame(guestMAC, gwMAC, guestIP, evil, 68, 67, []byte("boot"))
	if v := f.EgressFromGuest(leak); v.Action != Drop {
		t.Fatalf("unicast DHCP egress to internet = %v, want Drop", v.Action)
	}
	if len(*denials) == 0 {
		t.Fatal("expected a deny reason for unicast DHCP egress")
	}

	// After the real server is snooped, unicast renewal to it is fine.
	ack := udpFrame(gwMAC, guestMAC, gwIP, guestIP, 67, 68, dhcpAckPayload(gwIP, gwIP, gwIP))
	if v := f.IngressToGuest(ack); v.Action != Pass {
		t.Fatalf("DHCP ACK ingress = %v, want Pass", v.Action)
	}
	renew := udpFrame(guestMAC, gwMAC, guestIP, gwIP, 68, 67, []byte("boot"))
	if v := f.EgressFromGuest(renew); v.Action != Pass {
		t.Fatalf("unicast DHCP renewal to server = %v, want Pass", v.Action)
	}
}

func TestParseDHCPReplyInfra(t *testing.T) {
	router := netip.MustParseAddr("192.168.252.1")
	dns := netip.MustParseAddr("192.168.252.1")
	server := netip.MustParseAddr("192.168.252.1")
	got := parseDHCPReplyInfra(dhcpAckPayload(router, dns, server))
	if len(got) != 3 {
		t.Fatalf("parsed %d addrs, want 3: %v", len(got), got)
	}
	for _, a := range got {
		if a != router {
			t.Fatalf("unexpected infra addr %v", a)
		}
	}
	// A request (op=1), a truncated payload, and a bad cookie all yield nil.
	req := dhcpAckPayload(router, dns, server)
	req[0] = 1
	if parseDHCPReplyInfra(req) != nil {
		t.Fatal("BOOTREQUEST must not yield infra addrs")
	}
	if parseDHCPReplyInfra([]byte("short")) != nil {
		t.Fatal("truncated payload must not yield infra addrs")
	}
	bad := dhcpAckPayload(router, dns, server)
	bad[bootpOptionsOff] = 0
	if parseDHCPReplyInfra(bad) != nil {
		t.Fatal("bad magic cookie must not yield infra addrs")
	}
}

// pinServer feeds f an allowed DNS answer pinning ip for ttl seconds.
func pinServer(t *testing.T, f *Filter, ip netip.Addr, ttl uint32) {
	t.Helper()
	resp := udpFrame(gwMAC, guestMAC, gwIP, guestIP, dnsPort, 34000,
		dnsResponseA(t, 1, "github.com", []arec{{ip: ip, ttl: ttl}}))
	if v := f.IngressToGuest(resp); v.Action != Pass {
		t.Fatalf("allowed DNS response = %v, want Pass", v.Action)
	}
}

// flowFrames builds frames on the guest:40000 <-> server:443 tuple.
type flowFrames struct{ server netip.Addr }

func (ff flowFrames) out(flags uint8) []byte {
	return tcpFlagsFrame(guestMAC, gwMAC, guestIP, ff.server, 40000, 443, flags)
}

func (ff flowFrames) in(flags uint8) []byte {
	return tcpFlagsFrame(gwMAC, guestMAC, ff.server, guestIP, 443, 40000, flags)
}

func wantAction(t *testing.T, what string, got Verdict, want Action) {
	t.Helper()
	if got.Action != want {
		t.Fatalf("%s = %v, want %v", what, got.Action, want)
	}
}

func TestFilterEstablishedFlowOutlivesPin(t *testing.T) {
	f, now, _ := newTestFilter(t, "github.com")
	learnInfra(t, f)
	server := netip.MustParseAddr("140.82.113.4")
	pinServer(t, f, server, 30)
	ff := flowFrames{server}

	wantAction(t, "SYN while pinned", f.EgressFromGuest(ff.out(tcpFlagSYN)), Pass)
	*now = now.Add(time.Hour) // far past the 30 s pin
	if f.pinned(server) {
		t.Fatal("pin should have expired")
	}
	wantAction(t, "egress ACK after pin expiry", f.EgressFromGuest(ff.out(tcpFlagACK)), Pass)
	wantAction(t, "ingress ACK after pin expiry", f.IngressToGuest(ff.in(tcpFlagACK)), Pass)

	// A new connection to the same address still needs a live pin.
	syn := tcpFlagsFrame(guestMAC, gwMAC, guestIP, server, 40001, 443, tcpFlagSYN)
	wantAction(t, "fresh SYN after pin expiry", f.EgressFromGuest(syn), Drop)
	// So does a re-used port: a bare SYN never rides a recorded flow.
	wantAction(t, "SYN on recorded tuple after pin expiry", f.EgressFromGuest(ff.out(tcpFlagSYN)), Drop)
}

func TestFilterFlowEndsAfterPinExpiry(t *testing.T) {
	cases := []struct {
		name string
		end  func(t *testing.T, f *Filter, now *time.Time, ff flowFrames)
	}{
		{"RST from guest", func(_ *testing.T, f *Filter, _ *time.Time, ff flowFrames) {
			f.EgressFromGuest(ff.out(tcpFlagRST | tcpFlagACK))
		}},
		{"RST from remote", func(_ *testing.T, f *Filter, _ *time.Time, ff flowFrames) {
			f.IngressToGuest(ff.in(tcpFlagRST))
		}},
		{"FIN then linger", func(t *testing.T, f *Filter, now *time.Time, ff flowFrames) {
			wantAction(t, "FIN", f.IngressToGuest(ff.in(tcpFlagFIN|tcpFlagACK)), Pass)
			*now = now.Add(flowCloseLinger - time.Second)
			wantAction(t, "half-closed flow within the linger", f.EgressFromGuest(ff.out(tcpFlagACK)), Pass)
			*now = now.Add(flowCloseLinger)
		}},
		{"idle timeout", func(_ *testing.T, _ *Filter, now *time.Time, _ flowFrames) {
			*now = now.Add(flowIdle)
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f, now, _ := newTestFilter(t, "github.com")
			learnInfra(t, f)
			server := netip.MustParseAddr("140.82.113.4")
			pinServer(t, f, server, 30)
			ff := flowFrames{server}
			wantAction(t, "SYN while pinned", f.EgressFromGuest(ff.out(tcpFlagSYN)), Pass)
			*now = now.Add(time.Minute)
			c.end(t, f, now, ff)
			wantAction(t, "egress after flow end", f.EgressFromGuest(ff.out(tcpFlagACK)), Drop)
			wantAction(t, "ingress after flow end", f.IngressToGuest(ff.in(tcpFlagACK)), Drop)
		})
	}
}

func TestFilterSYNToUnpinnedRecordsNoFlow(t *testing.T) {
	f, _, _ := newTestFilter(t, "github.com")
	learnInfra(t, f)
	ff := flowFrames{netip.MustParseAddr("203.0.113.9")}
	wantAction(t, "SYN to unpinned", f.EgressFromGuest(ff.out(tcpFlagSYN)), Drop)
	wantAction(t, "ACK on that tuple", f.EgressFromGuest(ff.out(tcpFlagACK)), Drop)
	if n := f.flows.Len(); n != 0 {
		t.Fatalf("flows recorded = %d, want 0", n)
	}
}

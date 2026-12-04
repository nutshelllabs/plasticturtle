package netfw

import (
	"fmt"
	"net/netip"
	"sync"
	"time"
)

// TTL bounds for pins derived from DNS answers. A record's own TTL is honored
// within these limits: the floor keeps a hostile TTL of 0 from making a name
// unreachable the instant after it resolves, and the ceiling keeps a very long
// TTL from pinning a since-moved CDN address for hours.
const (
	minPinTTL = 30 * time.Second
	maxPinTTL = 10 * time.Minute
)

// Action is the verdict for one frame.
type Action int

const (
	// Pass forwards the frame unchanged.
	Pass Action = iota
	// Drop discards the frame.
	Drop
	// Replace forwards ReplacementFrame instead of the original, in the same
	// direction.
	Replace
	// Reply discards the original and sends ReplacementFrame back toward the
	// frame's sender instead. It is how a DNS query for a disallowed name is
	// answered locally (NXDOMAIN) without the query ever leaving the shim.
	Reply
)

// Verdict is what Filter returns for a frame: an action and, for Replace or
// Reply, the substitute bytes. A short Reason is attached to denials for logging.
type Verdict struct {
	Action           Action
	ReplacementFrame []byte
	Reason           string
}

var (
	pass = Verdict{Action: Pass}
	drop = Verdict{Action: Drop}
)

// Filter applies a domain policy to a guest's frames by DNS-pinning. It is safe
// for concurrent use: the two relay directions call EgressFromGuest and
// IngressToGuest from separate goroutines, and both touch the pin and flow
// tables.
type Filter struct {
	matcher *Matcher
	now     func() time.Time

	mu   sync.Mutex
	pins *PinTable
	// flows is the set of TCP connections the guest opened to a pinned
	// address. A recorded flow keeps passing after its pin expires, so a
	// long-lived connection is not cut off by a short DNS TTL.
	flows *FlowTable
	// infra is the set of host-side infrastructure addresses learned from DHCP
	// replies (router, DNS server, DHCP server identifier). The host runs pt's
	// SSH control channel and port forwards from these addresses, so traffic
	// with them is not subject to the domain policy: ingress from infra always
	// passes, egress to infra passes only as reply traffic (TCP ACK set) so the
	// guest still cannot initiate connections to host services. It is also the
	// only place DNS may go: the host's resolver lives here.
	infra map[netip.Addr]struct{}

	// onDeny, if set, is called (without the lock held) with a short reason each
	// time a frame is dropped or rewritten. The shim uses it to log the domain a
	// user likely needs to add to their allowlist.
	onDeny func(reason string)
}

// Config configures a Filter.
type Config struct {
	// Allow is the normalized allowlist (config.ResolvedNetwork.Allow).
	Allow []string
	// Now overrides the clock; nil means time.Now. Tests inject a fake.
	Now func() time.Time
	// OnDeny, if set, receives a one-line reason for each denied flow.
	OnDeny func(reason string)
}

// New builds a Filter for a restricted policy. A Filter is only meaningful under
// NetRestricted; the open policy runs no filter at all (the shim relays raw).
func New(cfg Config) *Filter {
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	return &Filter{
		matcher: NewMatcher(cfg.Allow),
		now:     now,
		pins:    NewPinTable(),
		flows:   NewFlowTable(),
		infra:   make(map[netip.Addr]struct{}),
		onDeny:  cfg.OnDeny,
	}
}

// EgressFromGuest rules on a frame the guest is sending outward. The default is
// Drop: only frames the policy positively permits are passed.
//
//   - ARP is passed (link-layer address resolution, not egress).
//   - IPv6 is dropped: pins are IPv4-only, so passing IPv6 would be an
//     unfiltered path around the whole policy.
//   - DNS (anything to port 53) is handled by handleDNSQuery: only a UDP,
//     single-question query to an infra address for an allowed name passes.
//     A query for a disallowed name is answered locally with NXDOMAIN (Reply)
//     and never leaves; everything else to port 53 is dropped.
//   - DHCP is passed to broadcast or to known infrastructure so the guest keeps
//     its lease. Unicast "DHCP" to arbitrary hosts is dropped: allowing it would
//     let the guest open a NAT mapping to a colluding server whose forged reply
//     would then poison the infra set.
//   - Reply traffic to infrastructure (TCP with ACK set) is passed — that is
//     the guest's half of pt's own SSH control channel and port forwards. A
//     bare SYN toward the host is still dropped: being reachable FROM the host
//     does not grant the guest access TO host services.
//   - A TCP frame on an established flow (see FlowTable) passes whether or not
//     its destination is still pinned. A bare SYN never matches a flow: a new
//     connection always needs a live pin, and passing that check is what
//     records the flow.
//   - Any other IPv4 frame is passed only if its destination is pinned.
func (f *Filter) EgressFromGuest(frame []byte) Verdict {
	switch etherType(frame) {
	case ethTypeARP:
		return pass
	case ethTypeIPv4:
		// handled below
	default:
		return f.deny("non-IPv4 egress (%s) dropped", ethTypeName(frame))
	}
	v, ok := parseIPv4(frame)
	if !ok {
		return f.deny("undecodable IPv4 egress dropped")
	}
	if sp, dp, ok := v.l4Ports(); ok {
		if dp == dnsPort {
			return f.handleDNSQuery(v)
		}
		if isDHCP(sp, dp) {
			if isLimitedBroadcast(v.dst) {
				return pass
			}
			if f.isInfra(v.dst) {
				return pass // unicast renewal to the known DHCP server
			}
			return f.deny("blocked DHCP-port egress to non-infrastructure %s", v.dst)
		}
	}
	now := f.now()
	k, flags, isTCP := tcpFlowKey(v, true)
	f.mu.Lock()
	_, toInfra := f.infra[v.dst.Unmap()]
	established := !toInfra && isTCP && f.matchFlowLocked(k, flags, now)
	allowed := toInfra || established || f.pins.Allowed(v.dst, now)
	if allowed && !toInfra && isTCP && flags&(tcpFlagSYN|tcpFlagACK) == tcpFlagSYN {
		f.flows.Open(k, now)
	}
	f.mu.Unlock()
	if toInfra && !v.tcpACK() {
		return f.deny("blocked guest-initiated egress to host %s", v.dst)
	}
	if allowed {
		return pass
	}
	return f.deny("blocked egress to %s (no allowed DNS answer pinned it)", v.dst)
}

// IngressToGuest rules on a frame arriving for the guest. It is where allowed
// DNS answers are pinned and disallowed ones are rewritten to NXDOMAIN.
//
//   - ARP and DHCP replies are passed; DHCP replies are also snooped for the
//     router/DNS/server-identifier addresses, which become the infra set. Only
//     ingress is snooped, and egress DHCP is restricted to broadcast/infra, so
//     the only party who can populate the set is the host's own DHCP server.
//   - A frame from port 53 of an infra address is the host resolver's answer
//     and goes to handleDNSResponse: an allowed name's A records are pinned,
//     a disallowed name's answer is replaced with NXDOMAIN, and anything that
//     is not a parseable UDP DNS response is dropped. This runs before the
//     general infra pass so the resolver's answers are still policy-filtered.
//     Port 53 from any other address is not DNS to the filter at all: it falls
//     through to the pin check, so a foreign resolver's answers pin nothing.
//   - Anything from an infra address passes: it is the host side of pt's SSH
//     control channel and port forwards.
//   - A TCP frame on an established flow the guest opened passes whether or
//     not its source is still pinned.
//   - Any other IPv4 frame passes only if its source is already pinned (it is
//     return traffic for a connection egress permitted).
func (f *Filter) IngressToGuest(frame []byte) Verdict {
	switch etherType(frame) {
	case ethTypeARP:
		return pass
	case ethTypeIPv4:
		// handled below
	default:
		return f.deny("non-IPv4 ingress (%s) dropped", ethTypeName(frame))
	}
	v, ok := parseIPv4(frame)
	if !ok {
		return f.deny("undecodable IPv4 ingress dropped")
	}
	if sp, dp, ok := v.l4Ports(); ok {
		if isDHCP(sp, dp) {
			f.snoopDHCPReply(v)
			return pass
		}
		if sp == dnsPort && f.isInfra(v.src) {
			return f.handleDNSResponse(v)
		}
	}
	now := f.now()
	k, flags, isTCP := tcpFlowKey(v, false)
	f.mu.Lock()
	_, fromInfra := f.infra[v.src.Unmap()]
	allowed := fromInfra ||
		(isTCP && f.matchFlowLocked(k, flags, now)) ||
		f.pins.Allowed(v.src, now)
	f.mu.Unlock()
	if allowed {
		return pass
	}
	return f.deny("dropped ingress from unpinned %s", v.src)
}

// tcpFlowKey returns the guest-first flow key and flag byte of a TCP frame, or
// ok=false if the frame is not TCP or is truncated. egress orients the frame as
// guest->remote; otherwise it is remote->guest.
func tcpFlowKey(v ipv4View, egress bool) (k flowKey, flags uint8, ok bool) {
	flags, ok = v.tcpFlags()
	if !ok {
		return flowKey{}, 0, false
	}
	sp, dp, _ := v.l4Ports() // the flags check already bounds the ports
	if egress {
		return flowKey{guest: v.src.Unmap(), remote: v.dst.Unmap(), guestPort: sp, remotePort: dp}, flags, true
	}
	return flowKey{guest: v.dst.Unmap(), remote: v.src.Unmap(), guestPort: dp, remotePort: sp}, flags, true
}

// matchFlowLocked reports whether a TCP frame with these flags belongs to the
// live recorded flow k, refreshing it if so. A bare SYN never matches, so a
// reused port toward an address whose pin has lapsed cannot ride an old
// record. FIN marks the flow closing; RST passes and removes it. f.mu must be
// held.
func (f *Filter) matchFlowLocked(k flowKey, flags uint8, now time.Time) bool {
	if flags&(tcpFlagSYN|tcpFlagACK) == tcpFlagSYN {
		return false
	}
	if !f.flows.Touch(k, now, flags&tcpFlagFIN != 0) {
		return false
	}
	if flags&tcpFlagRST != 0 {
		f.flows.Remove(k)
	}
	return true
}

// maxInfra bounds the infra set. A well-behaved DHCP server names a handful of
// addresses; the cap only matters if something on the link misbehaves.
const maxInfra = 32

// snoopDHCPReply harvests infrastructure addresses from a DHCP reply, plus the
// reply's own source address (the server that answered). Addresses accumulate
// for the VM's lifetime: infrastructure does not move, and expiring the host
// out of its own control channel would strand the session.
func (f *Filter) snoopDHCPReply(v ipv4View) {
	payload, ok := v.udpPayload()
	if !ok {
		return
	}
	addrs := parseDHCPReplyInfra(payload)
	if len(addrs) == 0 {
		return
	}
	addrs = append(addrs, v.src)
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, a := range addrs {
		if len(f.infra) >= maxInfra {
			break
		}
		if a.IsUnspecified() {
			continue
		}
		f.infra[a.Unmap()] = struct{}{}
	}
}

// handleDNSQuery rules on a guest frame to port 53. DNS goes only to the host's
// resolver, over UDP, one question at a time, and only for allowed names:
//
//   - Non-UDP (DNS over TCP, the truncated-answer fallback) is dropped: a TCP
//     stream to :53 is a two-way channel the name check cannot see into.
//   - UDP to a non-infra address is dropped: an out-of-band resolver could
//     answer with any address, or carry data in the query itself.
//   - A payload that is not a single-question query is dropped, so the name
//     the policy checks is the only name the query carries.
//   - A disallowed name is answered at once with a locally built NXDOMAIN sent
//     back to the guest (Reply). The query never leaves the shim, so it cannot
//     carry data to that name's authoritative server, and the guest does not
//     wait out a timeout per denied name.
func (f *Filter) handleDNSQuery(v ipv4View) Verdict {
	if v.proto != protoUDP {
		return f.deny("blocked non-UDP DNS egress to %s", v.dst)
	}
	if !f.isInfra(v.dst) {
		return f.deny("blocked DNS to non-infrastructure resolver %s", v.dst)
	}
	payload, ok := v.udpPayload()
	if !ok {
		return f.deny("dropped undecodable DNS egress to %s", v.dst)
	}
	q, ok := parseDNSQuery(payload)
	if !ok {
		return f.deny("dropped malformed DNS query to %s", v.dst)
	}
	if f.matcher.Match(q.name) {
		return pass // pinning happens on the answer
	}
	nx, err := buildNXDOMAIN(q.id, q.question)
	if err != nil {
		return f.deny("dropped DNS query for %q (not in allowlist)", q.name)
	}
	f.reportDeny("blocked DNS for %q (not in allowlist)", q.name)
	return Verdict{Action: Reply, ReplacementFrame: replyUDPPayload(v, nx), Reason: "nxdomain " + q.name}
}

// handleDNSResponse rules on a frame from the host resolver (port 53 of an
// infra address): it pins allowed answers and rewrites disallowed ones. Only
// this path pins addresses. Anything that is not a parseable UDP response is
// dropped — the resolver has no business sending it, and passing it would make
// the resolver's address a blind spot in the filter.
//
// A disallowed answer should not arise, since such queries never leave the
// shim; it is still rewritten in case the resolver volunteers one.
func (f *Filter) handleDNSResponse(v ipv4View) Verdict {
	payload, ok := v.udpPayload()
	if !ok {
		return f.deny("dropped non-UDP or undecodable ingress from resolver %s:53", v.src)
	}
	resp := parseDNSResponse(payload)
	if !resp.ok {
		return f.deny("dropped unparseable DNS response from %s", v.src)
	}
	if !f.matcher.Match(resp.qname) {
		if nx, ok := nxdomainFrame(v, payload); ok {
			f.reportDeny("blocked DNS for %q (not in allowlist)", resp.qname)
			return Verdict{Action: Replace, ReplacementFrame: nx, Reason: "nxdomain " + resp.qname}
		}
		return f.deny("dropped unparse-rewritable DNS for %q", resp.qname)
	}
	now := f.now()
	f.mu.Lock()
	for _, a := range resp.arecords {
		f.pins.Pin(a.ip, now.Add(clampTTL(a.ttl)))
	}
	f.mu.Unlock()
	return pass
}

// clampTTL converts a DNS TTL (seconds) into a pin lifetime within [minPinTTL,
// maxPinTTL].
func clampTTL(ttlSeconds uint32) time.Duration {
	d := time.Duration(ttlSeconds) * time.Second
	if d < minPinTTL {
		return minPinTTL
	}
	if d > maxPinTTL {
		return maxPinTTL
	}
	return d
}

// isInfra reports whether ip is a known host infrastructure address.
func (f *Filter) isInfra(ip netip.Addr) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.infra[ip.Unmap()]
	return ok
}

// PinnedCount reports the number of live pins, for tests and metrics.
func (f *Filter) PinnedCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.pins.Len()
}

// pinned reports whether ip is currently allowed, for tests.
func (f *Filter) pinned(ip netip.Addr) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.pins.Allowed(ip, f.now())
}

func (f *Filter) deny(format string, args ...any) Verdict {
	f.reportDeny(format, args...)
	return drop
}

func (f *Filter) reportDeny(format string, args ...any) {
	if f.onDeny != nil {
		f.onDeny(fmt.Sprintf(format, args...))
	}
}

func isDHCP(src, dst uint16) bool {
	return (src == dhcpPort1 || src == dhcpPort2) && (dst == dhcpPort1 || dst == dhcpPort2)
}

func ethTypeName(frame []byte) string {
	switch etherType(frame) {
	case ethTypeIPv6:
		return "IPv6"
	case ethTypeARP:
		return "ARP"
	case 0:
		return "runt"
	default:
		return fmt.Sprintf("0x%04x", etherType(frame))
	}
}

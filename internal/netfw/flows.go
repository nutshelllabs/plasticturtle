package netfw

import (
	"net/netip"
	"time"
)

// Flow-table limits. A flow outlives the DNS pin that admitted it: once the
// guest has opened a TCP connection to a pinned address, that connection keeps
// passing traffic until it closes or goes idle, so a long streaming response is
// not cut off when a short-TTL pin lapses mid-stream.
const (
	// maxFlows bounds the table so a guest cannot exhaust host memory by
	// opening connections. At capacity, expired entries are dropped first, then
	// the least-recently-seen flow is evicted.
	maxFlows = 16384
	// flowIdle is how long an open flow survives without traffic. It sits
	// comfortably above the 2 h default TCP keepalive idle on macOS and Linux,
	// so a keepalive-enabled pooled connection stays recorded.
	flowIdle = 4 * time.Hour
	// flowCloseLinger is the idle timeout once either side has sent FIN. FIN
	// does not end the flow outright: a half-closed stream still carries data
	// and the final ACKs. It is generous so a guest that half-closes and then
	// waits on a slow reply is not cut off; traffic still refreshes it.
	flowCloseLinger = 120 * time.Second
)

// flowKey identifies a guest TCP connection, oriented guest-first whichever
// direction the frame travels. Addresses are stored Unmap()ed.
type flowKey struct {
	guest, remote         netip.Addr
	guestPort, remotePort uint16
}

type flowState struct {
	lastSeen time.Time
	closing  bool // FIN seen in either direction
}

// FlowTable records the TCP connections the guest opened while their
// destination was pinned. Like PinTable it is a plain data structure: access is
// guarded by the Filter's mutex.
type FlowTable struct {
	flows map[flowKey]flowState
}

// NewFlowTable returns an empty table.
func NewFlowTable() *FlowTable {
	return &FlowTable{flows: make(map[flowKey]flowState)}
}

// Open records (or re-opens) the flow k as live and open as of now.
func (t *FlowTable) Open(k flowKey, now time.Time) {
	if _, ok := t.flows[k]; !ok && len(t.flows) >= maxFlows {
		t.evict(now)
	}
	t.flows[k] = flowState{lastSeen: now}
}

// Touch reports whether k is a live flow as of now, refreshing its last-seen
// time if so; fin marks it closing, which shortens its idle timeout. Expired
// entries are dropped lazily on lookup, as pins are.
func (t *FlowTable) Touch(k flowKey, now time.Time, fin bool) bool {
	st, ok := t.flows[k]
	if !ok {
		return false
	}
	if st.expired(now) {
		delete(t.flows, k)
		return false
	}
	st.lastSeen = now
	st.closing = st.closing || fin
	t.flows[k] = st
	return true
}

// Remove deletes k, as on RST.
func (t *FlowTable) Remove(k flowKey) { delete(t.flows, k) }

// Len reports the number of entries, expired or not. Intended for tests.
func (t *FlowTable) Len() int { return len(t.flows) }

func (st flowState) expired(now time.Time) bool {
	idle := flowIdle
	if st.closing {
		idle = flowCloseLinger
	}
	return !now.Before(st.lastSeen.Add(idle))
}

// evict makes room at capacity: it drops every expired entry and, if none
// were, the least-recently-seen one. Called only when the table is full, so
// the O(n) scan is rare and bounded by maxFlows.
func (t *FlowTable) evict(now time.Time) {
	var victim flowKey
	var oldest time.Time
	found := false
	for k, st := range t.flows {
		if st.expired(now) {
			delete(t.flows, k)
			continue
		}
		if !found || st.lastSeen.Before(oldest) {
			victim, oldest, found = k, st.lastSeen, true
		}
	}
	if len(t.flows) >= maxFlows && found {
		delete(t.flows, victim)
	}
}

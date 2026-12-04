package netfw

import (
	"net/netip"
	"testing"
	"time"
)

func testFlowKey(i int) flowKey {
	return flowKey{
		guest:      guestIP,
		remote:     netip.AddrFrom4([4]byte{10, byte(i >> 16), byte(i >> 8), byte(i)}),
		guestPort:  40000,
		remotePort: 443,
	}
}

func TestFlowTableIdleAndClosing(t *testing.T) {
	base := time.Unix(1_700_000_000, 0)
	ft := NewFlowTable()
	k := testFlowKey(1)
	ft.Open(k, base)
	if !ft.Touch(k, base.Add(flowIdle-time.Second), false) {
		t.Fatal("open flow should be live within the idle timeout")
	}
	at := base.Add(flowIdle - time.Second)
	if !ft.Touch(k, at, true) {
		t.Fatal("FIN on a live flow should still match")
	}
	if ft.Touch(k, at.Add(flowCloseLinger), false) {
		t.Fatal("closing flow should expire after the linger")
	}
	if ft.Len() != 0 {
		t.Fatal("expired flow should be dropped lazily on lookup")
	}
}

func TestFlowTableEviction(t *testing.T) {
	base := time.Unix(1_700_000_000, 0)
	ft := NewFlowTable()
	for i := range maxFlows {
		ft.Open(testFlowKey(i), base.Add(time.Duration(i)*time.Millisecond))
	}
	now := base.Add(time.Minute)

	// Full and nothing expired: the least-recently-seen flow goes.
	ft.Open(testFlowKey(maxFlows), now)
	if ft.Len() != maxFlows {
		t.Fatalf("len = %d, want %d", ft.Len(), maxFlows)
	}
	if ft.Touch(testFlowKey(0), now, false) {
		t.Fatal("least-recently-seen flow should have been evicted")
	}
	if !ft.Touch(testFlowKey(maxFlows), now, false) || !ft.Touch(testFlowKey(1), now, false) {
		t.Fatal("new and remaining flows should be present")
	}

	// Full with expired entries: every expired one is dropped, live ones kept.
	later := base.Add(flowIdle + time.Hour)
	ft.Open(testFlowKey(1), later) // existing key: refreshed, no eviction
	ft.Open(testFlowKey(maxFlows+1), later)
	if ft.Len() != 2 {
		t.Fatalf("len after expiry sweep = %d, want 2", ft.Len())
	}
	if !ft.Touch(testFlowKey(1), later, false) {
		t.Fatal("live flow should survive the expiry sweep")
	}
}

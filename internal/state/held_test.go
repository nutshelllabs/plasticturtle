package state

import (
	"context"
	"os"
	"reflect"
	"sort"
	"testing"
	"time"

	"github.com/kenkeiter/plasticturtle/internal/tart"
)

// deadHeld builds a held record whose supervisor is gone, as every stopped
// held instance's is.
func deadHeld(t *testing.T, key string, st InstanceState) (string, *Instance) {
	t.Helper()
	id := HeldProjectID(key)
	name, err := NewHeldInstanceName(id)
	if err != nil {
		t.Fatal(err)
	}
	return id, &Instance{
		InstanceName:    name,
		Lifecycle:       LifecycleHeld,
		Key:             key,
		State:           st,
		SupervisorPID:   1 << 30,
		SupervisorStart: 999999,
		CreatedAt:       time.Now().Add(-time.Hour),
		Graceful:        true,
	}
}

func TestHeldNamesAndIDs(t *testing.T) {
	id := HeldProjectID("owner/1")
	if !projectIDPattern.MatchString(id) {
		t.Fatalf("held id %q is not a project id", id)
	}
	if id == ProjectID("owner/1") {
		t.Error("held ids are not domain-separated from project ids")
	}
	name, err := NewHeldInstanceName(id)
	if err != nil {
		t.Fatal(err)
	}
	if !HeldInstanceNamePattern.MatchString(name) || InstanceNamePattern.MatchString(name) || !OwnedVMName(name) {
		t.Errorf("held name %q has the wrong shape", name)
	}
	if got := projectIDFromInstanceName(name); got != id {
		t.Errorf("id from %q = %q, want %q", name, got, id)
	}
}

func TestGCKeepsStoppedHeldInstance(t *testing.T) {
	s := newTestStore(t)
	id, inst := deadHeld(t, "owner/stopped", StateStopped)
	if err := s.WriteInstance(id, inst); err != nil {
		t.Fatal(err)
	}
	vm := localVM(inst.InstanceName)
	vm.State = tart.StateStopped
	tc := newFakeTart(vm)

	if err := s.GC(context.Background(), tc); err != nil {
		t.Fatalf("GC: %v", err)
	}
	if got := tc.names(); !reflect.DeepEqual(got, []string{inst.InstanceName}) {
		t.Errorf("vms after GC = %v, want the held clone kept", got)
	}
	got, err := s.ReadInstance(id)
	if err != nil || got == nil || got.State != StateStopped || !got.Graceful {
		t.Errorf("record after GC = %+v, %v; want it untouched", got, err)
	}
}

func TestGCForceStopsUnsupervisedRunningHeldInstance(t *testing.T) {
	s := newTestStore(t)
	id, inst := deadHeld(t, "owner/running", StateRunning)
	inst.VMIP = "192.168.64.9"
	if err := s.WriteInstance(id, inst); err != nil {
		t.Fatal(err)
	}
	tc := newFakeTart(localVM(inst.InstanceName))

	if err := s.GC(context.Background(), tc); err != nil {
		t.Fatalf("GC: %v", err)
	}
	if got := tc.names(); !reflect.DeepEqual(got, []string{inst.InstanceName}) {
		t.Errorf("vms after GC = %v, want the held clone kept", got)
	}
	if len(tc.stopped) == 0 || len(tc.deleted) != 0 {
		t.Errorf("stopped=%v deleted=%v; want a stop and no delete", tc.stopped, tc.deleted)
	}
	got, err := s.ReadInstance(id)
	if err != nil || got == nil || got.State != StateStopped || got.VMIP != "" || got.Graceful {
		t.Errorf("record after GC = %+v, %v; want stopped, no address, not graceful", got, err)
	}
}

func TestGCSweepsUnclaimedHeldClone(t *testing.T) {
	s := newTestStore(t)
	id, inst := deadHeld(t, "owner/claimed", StateStopped)
	if err := s.WriteInstance(id, inst); err != nil {
		t.Fatal(err)
	}
	// A leftover clone of the same key is this root's and is swept; a clone
	// of a key with no state dir here may be another root's and is kept.
	stale, err := NewHeldInstanceName(id)
	if err != nil {
		t.Fatal(err)
	}
	foreign, err := NewHeldInstanceName(HeldProjectID("owner/gone"))
	if err != nil {
		t.Fatal(err)
	}
	tc := newFakeTart(localVM(inst.InstanceName), localVM(stale), localVM(foreign), localVM("pth-not-ours"))

	if err := s.GC(context.Background(), tc); err != nil {
		t.Fatalf("GC: %v", err)
	}
	want := []string{inst.InstanceName, foreign, "pth-not-ours"}
	sort.Strings(want)
	if got := tc.names(); !reflect.DeepEqual(got, want) {
		t.Errorf("vms after GC = %v, want the stale clone swept and the rest kept", got)
	}
	if _, err := os.Stat(s.ProjectDir(id)); err != nil {
		t.Errorf("held state dir removed: %v", err)
	}
}

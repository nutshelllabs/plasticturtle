package supervisor

import (
	"context"
	"errors"
	"io"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kenkeiter/plasticturtle/internal/config"
	"github.com/kenkeiter/plasticturtle/internal/headless"
	"github.com/kenkeiter/plasticturtle/internal/ptcfg"
	"github.com/kenkeiter/plasticturtle/internal/state"
	"github.com/kenkeiter/plasticturtle/internal/tart"
)

// heldRunningWaiters: the boot deadline and the heartbeat. A held instance has
// no session poll.
const heldRunningWaiters = 2

// newHeldHarness turns the harness into a held instance, as `vm create` (or
// `vm start`, when start is set and the clone already exists) would spawn it.
func newHeldHarness(t *testing.T, start bool) *harness {
	t.Helper()
	h := newHarness(t)
	key := "elf/owner-1"
	id := state.HeldProjectID(key)
	name, err := state.NewHeldInstanceName(id)
	if err != nil {
		t.Fatal(err)
	}
	h.projectID, h.instance = id, name
	h.fake.SetIP(name, "127.0.0.1")
	h.deps.Trust = nil // a held instance must not need one
	h.params = &Params{
		ProjectID:    id,
		InstanceName: name,
		StateRoot:    h.store.Root,
		Held:         &Held{Key: key, Start: start},
		Config: &config.Resolved{
			Image:   baseImage,
			Network: config.ResolvedNetwork{Policy: config.NetOpen},
		},
	}
	if start {
		if err := h.fake.Clone(context.Background(), baseImage, name); err != nil {
			t.Fatal(err)
		}
	}

	lk, err := h.store.Lock(id)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lk.Unlock() }()
	err = h.store.WriteInstance(id, &state.Instance{
		InstanceName: name, Lifecycle: state.LifecycleHeld, Key: key, Image: baseImage,
		State: state.StateCreating, CreatedAt: h.clk.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// guestShutdown makes the fake guest answer the shutdown command with status,
// halting the VM when status is 0, and counts how often it was asked.
func (h *harness) guestShutdown(status int) *atomic.Int32 {
	var asked atomic.Int32
	h.srv.SetExecHandler(func(cmd string, _ io.Reader, _, _ io.Writer) int {
		if cmd != guestShutdownCommand {
			return 0
		}
		asked.Add(1)
		if status == 0 {
			_ = h.fake.Stop(context.Background(), h.instance, false)
		}
		return status
	})
	return &asked
}

// settleSteps is how many readiness intervals a guest that keeps passing must
// sit through, after its first passing probe, before the boot publishes running.
const settleSteps = int(ptcfg.GuestReadySettle / ptcfg.GuestReadyInterval)

// holdSteady lets n readiness intervals elapse, each one once the boot is
// asleep between probes.
func (h *harness) holdSteady(n int) {
	h.t.Helper()
	for range n {
		h.clk.BlockUntil(heldRunningWaiters + 1) // the readiness sleep
		h.clk.Advance(ptcfg.GuestReadyInterval)
	}
}

// heldRunning takes a guest whose next probe passes through the settle window
// and waits for the running state.
func (h *harness) heldRunning() {
	h.t.Helper()
	h.holdSteady(settleSteps)
	h.awaitHeldRunning()
}

// awaitHeldRunning waits for the running state. Unlike the interactive
// lifecycle there is no watcher that arms only after publishing, so the
// clock's waiter count cannot say the boot is over; the record can.
func (h *harness) awaitHeldRunning() {
	h.t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if h.instanceState() == state.StateRunning {
			h.clk.BlockUntil(heldRunningWaiters)
			return
		}
	}
	h.t.Fatalf("state = %q, want running", h.instanceState())
}

// stillCreating asserts the boot went back to sleep between probes without
// publishing running.
func (h *harness) stillCreating(why string) {
	h.t.Helper()
	h.clk.BlockUntil(heldRunningWaiters + 1)
	if got := h.instanceState(); got != state.StateCreating {
		h.t.Fatalf("state = %q %s, want creating", got, why)
	}
}

func TestHeldStopShutsTheGuestDownAndKeepsEverything(t *testing.T) {
	h := newHeldHarness(t, false)
	asked := h.guestShutdown(0)
	h.start()
	h.heldRunning()

	h.cancel() // the same request as SIGTERM
	if err := h.finish(); err != nil {
		t.Fatalf("Run: %v", err)
	}
	inst := h.instanceRecord()
	if inst == nil || inst.State != state.StateStopped || !inst.Graceful || inst.Failure != nil {
		t.Fatalf("record = %+v, want stopped, graceful, no failure", inst)
	}
	if !inst.Held() || inst.Key != "elf/owner-1" {
		t.Errorf("record lost its held identity: %+v", inst)
	}
	if asked.Load() != 1 {
		t.Errorf("guest was asked to shut down %d times, want 1", asked.Load())
	}
	if n := h.tc.n("StopForce"); n != 0 {
		t.Errorf("forced stop used %d times after a clean guest shutdown", n)
	}
	if got := h.fake.Existing(); !reflect.DeepEqual(got, []string{baseImage, h.instance}) {
		t.Errorf("vms = %v, want the clone kept", got)
	}
	if !h.projectDirExists() {
		t.Error("held state directory was removed by a stop")
	}
}

func TestHeldStopFallsBackToPowerOff(t *testing.T) {
	h := newHeldHarness(t, false)
	h.guestShutdown(1) // sudo refused
	h.fake.StrictStop()
	h.start()
	h.heldRunning()

	h.cancel()
	if err := h.finish(); err != nil {
		t.Fatalf("Run: %v", err)
	}
	inst := h.instanceRecord()
	if inst.State != state.StateStopped || inst.Graceful {
		t.Errorf("record = %+v, want stopped and not graceful", inst)
	}
	if n := h.tc.n("StopForce"); n != 1 {
		t.Errorf("forced stops = %d, want 1", n)
	}
}

func TestHeldStartBootsTheExistingClone(t *testing.T) {
	h := newHeldHarness(t, true)
	h.guestShutdown(0)
	h.start()
	h.heldRunning()
	if n := h.tc.n("Clone"); n != 0 {
		t.Errorf("start cloned %d times", n)
	}
	h.cancel()
	if err := h.finish(); err != nil {
		t.Fatalf("Run: %v", err)
	}
}

func TestHeldBootFailuresAreClassified(t *testing.T) {
	cases := []struct {
		name  string
		start bool
		arm   func(h *harness)
		want  headless.Code
	}{
		{"vm limit", false, func(h *harness) { h.fake.FailNextRun(tart.StderrVMLimit) }, headless.CodeVMLimit},
		{"shim exited", false, func(h *harness) { h.fake.FailNextRun(tart.StderrSoftnetFailed) }, headless.CodeFirewallRefused},
		{"other run failure", false, func(h *harness) { h.fake.FailNextRun("Error: something else") }, headless.CodeBootFailed},
		{"missing image", false, func(h *harness) { h.params.Config.Image = "nope" }, headless.CodeImageNotFound},
		{"no shim", false, func(h *harness) {
			h.params.Config.Network = config.ResolvedNetwork{Policy: config.NetRestricted}
		}, headless.CodeFirewallUnavailable},
		{"start hits the vm limit", true, func(h *harness) { h.fake.FailNextRun(tart.StderrVMLimit) }, headless.CodeVMLimit},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHeldHarness(t, tc.start)
			tc.arm(h)
			h.start()
			if err := h.finish(); err == nil {
				t.Fatal("Run returned nil after a failed boot")
			}
			inst := h.instanceRecord()
			if inst == nil || inst.State != state.StateStopped || inst.Failure == nil {
				t.Fatalf("record = %+v, want stopped with a failure", inst)
			}
			if got := headless.Code(inst.Failure.Code); got != tc.want {
				t.Errorf("failure = %s (%s), want %s", got, inst.Failure.Message, tc.want)
			}
			want := []string{baseImage}
			if tc.start {
				want = []string{baseImage, h.instance} // a failed start keeps the clone
			}
			if got := h.fake.Existing(); !reflect.DeepEqual(got, want) {
				t.Errorf("vms = %v, want %v", got, want)
			}
		})
	}
}

func TestHeldVMDeathIsRecorded(t *testing.T) {
	h := newHeldHarness(t, false)
	h.start()
	h.heldRunning()

	h.fake.Process(h.instance).Exit(errors.New("hypervisor fault"))
	if err := h.finish(); err == nil {
		t.Fatal("Run returned nil after the VM died")
	}
	inst := h.instanceRecord()
	if inst.State != state.StateStopped || inst.Failure == nil || inst.Failure.Code != string(headless.CodeTartFailed) {
		t.Errorf("record = %+v, want stopped with a tart_failed failure", inst)
	}
	if got := h.fake.Existing(); !reflect.DeepEqual(got, []string{baseImage, h.instance}) {
		t.Errorf("vms = %v, want the clone kept", got)
	}
}

func TestHeldParamsAreChecked(t *testing.T) {
	h := newHeldHarness(t, false)
	good := *h.params

	bad := good
	bad.Held = &Held{Key: "some other key"}
	if err := bad.validate(); err == nil || !strings.Contains(err.Error(), "held id") {
		t.Errorf("mismatched key accepted: %v", err)
	}
	bad = good
	bad.InstanceName = "pt-" + good.ProjectID + "-00000000"
	if err := bad.validate(); err == nil {
		t.Error("an interactive name was accepted for a held instance")
	}
	if err := good.validate(); err != nil {
		t.Errorf("valid held params rejected: %v", err)
	}
}

// TestBootFollowsTheGuestToItsRealAddress: tart ip can first report a stale
// lease that the clone inherited with its image's MAC. The boot has to notice
// the guest's real address rather than probe the stale one until it times out.
func TestBootFollowsTheGuestToItsRealAddress(t *testing.T) {
	h := newHeldHarness(t, false)
	h.guestShutdown(0)
	h.fake.SetIP(h.instance, "192.0.2.1") // TEST-NET-1: nothing answers
	h.start()

	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
		if len(h.log.withPrefix("guest address is 192.0.2.1")) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("boot never resolved the stale address")
		}
	}
	h.fake.SetIP(h.instance, "127.0.0.1")
	h.clk.BlockUntil(heldRunningWaiters + 1) // the probe's backoff sleep
	h.clk.Advance(time.Second)
	h.heldRunning()
	if inst := h.instanceRecord(); inst.VMIP != "127.0.0.1" {
		t.Errorf("published address = %q, want the guest's real one", inst.VMIP)
	}
	h.cancel()
	if err := h.finish(); err != nil {
		t.Fatalf("Run: %v", err)
	}
}

// TestHeldBootWaitsUntilTheGuestRunsACommand: a real guest's second boot
// completes the supervisor's handshake and then cannot serve a caller for
// several seconds. `vm start` reports ready from the published state, so a held
// boot must stay creating until a fresh connection has run a command, and
// keeps running one for the settle window.
func TestHeldBootWaitsUntilTheGuestRunsACommand(t *testing.T) {
	h := newHeldHarness(t, true)
	var ready atomic.Bool
	var probes atomic.Int32
	h.srv.SetExecHandler(func(cmd string, _ io.Reader, _, _ io.Writer) int {
		switch cmd {
		case "true":
			probes.Add(1)
			if !ready.Load() {
				return 1
			}
		case guestShutdownCommand:
			_ = h.fake.Stop(context.Background(), h.instance, false)
		}
		return 0
	})
	h.start()

	eventually(t, "a readiness probe", func() bool { return probes.Load() > 0 })
	h.stillCreating("while the guest cannot run a command")

	ready.Store(true)
	h.clk.Advance(time.Second)
	h.holdSteady(settleSteps - 1)
	h.stillCreating("before the guest has held steady for the settle window")
	h.holdSteady(1)
	h.awaitHeldRunning()
	if len(h.log.withPrefix("guest not ready yet")) == 0 {
		t.Error("the failed probe was not logged")
	}
	h.cancel()
	if err := h.finish(); err != nil {
		t.Fatalf("Run: %v", err)
	}
}

// TestHeldReadinessLapseRestartsTheSettleWindow: a real first boot passes the
// readiness probe and then stalls every handshake for several seconds. A probe
// that fails inside the settle window must cost the whole window again,
// counted from the guest's recovery.
func TestHeldReadinessLapseRestartsTheSettleWindow(t *testing.T) {
	const failing = 6 // the first probe passes; the sixth fails
	h := newHeldHarness(t, false)
	var probes atomic.Int32
	h.srv.SetExecHandler(func(cmd string, _ io.Reader, _, _ io.Writer) int {
		switch cmd {
		case "true":
			if probes.Add(1) == failing {
				return 1
			}
		case guestShutdownCommand:
			_ = h.fake.Stop(context.Background(), h.instance, false)
		}
		return 0
	})
	h.start()

	h.holdSteady(failing - 1) // probes 2..6; the last one fails
	h.stillCreating("after the guest's readiness lapsed")
	if got := h.log.withPrefix("guest readiness lapsed after 5s"); len(got) != 1 {
		t.Errorf("lapse log lines = %q, want one naming 5s", got)
	}
	h.holdSteady(1) // the guest recovers: the window starts again
	h.holdSteady(settleSteps - 1)
	h.stillCreating("before a full window after the recovery")
	h.holdSteady(1)
	h.awaitHeldRunning()

	h.cancel()
	if err := h.finish(); err != nil {
		t.Fatalf("Run: %v", err)
	}
}

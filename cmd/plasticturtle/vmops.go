package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/kenkeiter/plasticturtle/internal/headless"
	"github.com/kenkeiter/plasticturtle/internal/ptcfg"
	"github.com/kenkeiter/plasticturtle/internal/shell"
	"github.com/kenkeiter/plasticturtle/internal/sshx"
	"github.com/kenkeiter/plasticturtle/internal/state"
	"github.com/kenkeiter/plasticturtle/internal/supervisor"
	"github.com/kenkeiter/plasticturtle/internal/sys"
	"github.com/kenkeiter/plasticturtle/internal/tart"
)

// The held lifecycle's verbs. Each one takes its key's lock, reconciles the
// record with reality (state.GCProject's held branch), decides, and releases
// before anything slow: the supervisor does the booting and stopping, and the
// verb waits on the record it publishes.

// vmEnv is the vm verbs' collaborators. The function fields are the seams the
// unit tests replace; openVMEnv fills them with the real thing.
type vmEnv struct {
	store *state.Store
	tart  tart.Client
	spawn shell.Spawner
	self  string // the pt binary, re-executed as `_supervise`
	clk   sys.Clock

	ready       func(ctx context.Context, ip string) bool
	dial        func(ctx context.Context, ip string) (*sshx.Client, error)
	terminate   func(pid int) error
	verifyShim  func() error
	tartVersion func(ctx context.Context) (string, error)
}

// Waits beyond the supervisor's own bounds. The supervisor gives up on a boot
// at ptcfg.BootTimeout and its teardown takes at most two stop timeouts, so a
// verb waiting longer than this is waiting on a supervisor that is wedged.
const (
	vmTeardownWait = 2*ptcfg.GracefulStopTimeout + 15*time.Second
	vmBootWait     = ptcfg.BootTimeout + vmTeardownWait
	vmLogTailLines = 20
)

func openVMEnv() (*vmEnv, error) {
	e, err := openEnv()
	if err != nil {
		return nil, err
	}
	self, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("locate the pt binary: %w", err)
	}
	creds := sshx.DefaultCredentials()
	return &vmEnv{
		store: e.Store,
		tart:  e.Tart,
		spawn: shell.RealSpawner(),
		self:  self,
		clk:   sys.RealClock(),
		ready: func(ctx context.Context, ip string) bool {
			// The same check the supervisor passes before it publishes a held
			// instance running, so `ready` has one definition.
			return sshx.ProbeGuest(ctx, net.JoinHostPort(ip, "22"), creds) == nil
		},
		dial: func(ctx context.Context, ip string) (*sshx.Client, error) {
			return sshx.Dial(ctx, net.JoinHostPort(ip, "22"), creds)
		},
		terminate:  func(pid int) error { return syscall.Kill(pid, syscall.SIGTERM) },
		verifyShim: func() error { return supervisor.VerifyShim(e.Store.ShimPath()) },
		tartVersion: func(ctx context.Context) (string, error) {
			return tart.Version(ctx, "", sys.RealRunner())
		},
	}, nil
}

// Output shapes. The json tags are the documented contract.

type vmNetwork struct {
	Policy string   `json:"policy"`
	Allow  []string `json:"allow"`
}

type vmView struct {
	Key       string         `json:"key"`
	Name      string         `json:"name"`
	Image     string         `json:"image"`
	State     string         `json:"state"`
	Ready     bool           `json:"ready"`
	IP        *string        `json:"ip"`
	CPU       *int           `json:"cpu"`
	Memory    *int           `json:"memory"`
	Network   vmNetwork      `json:"network"`
	CreatedAt time.Time      `json:"created_at"`
	Failure   *state.Failure `json:"failure"`

	ReversePorts []headless.ReversePort `json:"reverse_ports"`
	Supervisor   vmSupervisor           `json:"supervisor"`
}

// vmSupervisor is the supervisor's own ssh connection, which carries the
// reverse forwards.
type vmSupervisor struct {
	Connected      bool       `json:"connected"`
	Reconnects     int        `json:"reconnects"`
	LastDisconnect *time.Time `json:"last_disconnect"`
}

type vmBooted struct {
	Key   string `json:"key"`
	Name  string `json:"name"`
	Image string `json:"image"`
	State string `json:"state"`
	IP    string `json:"ip"`
	Ready bool   `json:"ready"`
}

type vmStopped struct {
	Key      string `json:"key"`
	State    string `json:"state"`
	Graceful bool   `json:"graceful"`
}

type vmDeleted struct {
	Key     string `json:"key"`
	Deleted bool   `json:"deleted"`
}

type vmVersion struct {
	PlasticTurtle string `json:"plasticturtle"`
	Contract      int    `json:"contract"`
	Tart          string `json:"tart"`
}

func internalf(format string, args ...any) error {
	return headless.Errorf(headless.CodeInternal, format, args...)
}

// lock takes the key's exclusive lock; a lock that cannot be had is busy.
func (v *vmEnv) lock(id string) (*state.Lock, error) {
	lk, err := v.store.Lock(id)
	if errors.Is(err, state.ErrLockBusy) {
		return nil, headless.Errorf(headless.CodeBusy, "another command holds this key's lock")
	}
	if err != nil {
		return nil, internalf("%v", err)
	}
	return lk, nil
}

// reconcile reads the key's record and settles it against supervisor liveness
// (an unsupervised held VM is force-stopped and recorded stopped). The caller
// holds the lock. A nil record means the key is unknown.
//
// A stopped record whose clone tart no longer has names no VM, so it is
// dropped and the key answers unknown_key. Only the record goes: the caller
// still holds the lock file, and RemoveProject must be the last thing done
// under it (locked does that for an unknown key; create writes a new record).
// This lives here rather than in GCProject because the interactive list GC
// runs that across every project, and only a verb on this key may drop it.
func (v *vmEnv) reconcile(ctx context.Context, id string) (*state.Instance, error) {
	inst, err := v.store.ReadInstance(id)
	if err != nil {
		return nil, internalf("%v", err)
	}
	if inst == nil {
		return nil, nil
	}
	if !inst.Held() {
		return nil, internalf("state %s is not a held instance", id)
	}
	if err := v.store.GCProject(ctx, v.tart, id); err != nil {
		return nil, internalf("reconcile: %v", err)
	}
	inst, err = v.store.ReadInstance(id)
	if err != nil {
		return nil, internalf("%v", err)
	}
	if inst == nil || inst.State != state.StateStopped {
		return inst, nil
	}
	switch _, err := v.tart.Get(ctx, inst.VM()); {
	case err == nil:
		return inst, nil
	case !errors.Is(err, tart.ErrNotFound):
		return nil, headless.Errorf(headless.CodeTartFailed, "%v", err)
	}
	if err := os.Remove(v.store.InstancePath(id)); err != nil {
		return nil, internalf("drop record of missing clone %s: %v", inst.VM(), err)
	}
	return nil, nil
}

// locked runs fn under the key's lock on its reconciled record. An unknown key
// is reported, and the empty state directory taking the lock made is removed
// as the last thing done under it.
func (v *vmEnv) locked(ctx context.Context, key string, fn func(id string, inst *state.Instance) error) error {
	id := state.HeldProjectID(key)
	lk, err := v.lock(id)
	if err != nil {
		return err
	}
	defer func() { _ = lk.Unlock() }()
	inst, err := v.reconcile(ctx, id)
	if err != nil {
		return err
	}
	if inst == nil {
		_ = v.store.GCProject(ctx, v.tart, id)
		return headless.Errorf(headless.CodeUnknownKey, "no vm with this key")
	}
	return fn(id, inst)
}

// preflight answers, before anything is cloned, the questions a create can
// answer cheaply: is the firewall there, does the image exist, is it free.
func (v *vmEnv) preflight(ctx context.Context, cfg *headless.Config) error {
	if cfg.Restricted() {
		if err := v.verifyShim(); err != nil {
			return headless.Errorf(headless.CodeFirewallUnavailable, "restricted network policy needs the firewall shim: %v", err)
		}
	}
	vms, err := v.tart.List(ctx)
	if err != nil {
		return headless.Errorf(headless.CodeTartFailed, "%v", err)
	}
	for _, vm := range vms {
		if vm.Name != cfg.Image {
			continue
		}
		if vm.Source == tart.SourceLocal && vm.State == tart.StateRunning {
			// Cloning a live disk gives an inconsistent copy.
			return headless.Errorf(headless.CodeImageInUse, "image %s is a running vm", cfg.Image)
		}
		return nil
	}
	if !strings.Contains(cfg.Image, "/") {
		return headless.Errorf(headless.CodeImageNotFound, "tart has no local vm named %s", cfg.Image)
	}
	return nil // a registry reference tart will pull
}

func (v *vmEnv) create(ctx context.Context, key string, cfg *headless.Config) (*vmBooted, error) {
	if err := v.preflight(ctx, cfg); err != nil {
		return nil, err
	}
	id := state.HeldProjectID(key)
	name, err := state.NewHeldInstanceName(id)
	if err != nil {
		return nil, internalf("%v", err)
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		return nil, internalf("%v", err)
	}

	lk, err := v.lock(id)
	if err != nil {
		return nil, err
	}
	existing, err := v.reconcile(ctx, id)
	if err != nil {
		_ = lk.Unlock()
		return nil, err
	}
	if existing != nil {
		_ = lk.Unlock()
		return nil, headless.Errorf(headless.CodeAlreadyExists, "a vm with this key exists (%s)", existing.InstanceName)
	}
	inst := &state.Instance{
		InstanceName: name,
		Lifecycle:    state.LifecycleHeld,
		Key:          key,
		Image:        cfg.Image,
		HeldConfig:   raw,
		State:        state.StateCreating,
		CreatedAt:    v.clk.Now(),
		Ports:        []state.PortMap{},
	}
	if err := v.launch(id, inst, cfg, false); err != nil {
		// The last mutation under the lock, as RemoveProject requires.
		_ = v.store.RemoveProject(id)
		_ = lk.Unlock()
		return nil, err
	}
	_ = lk.Unlock()

	running, err := v.waitRunning(ctx, id)
	if err != nil {
		v.discardCreate(ctx, id, name)
		return nil, err
	}
	return bootedView(running), nil
}

// discardCreate removes everything a failed create made, once its supervisor
// has exited, so the same key can simply be created again.
func (v *vmEnv) discardCreate(ctx context.Context, id, name string) {
	v.awaitSupervisorExit(id)
	lk, err := v.lock(id)
	if err != nil {
		return
	}
	defer func() { _ = lk.Unlock() }()
	_ = state.ForceDeleteVM(ctx, v.tart, name)
	_ = v.store.RemoveProject(id)
}

func (v *vmEnv) start(ctx context.Context, key string, given *headless.Config) (*vmBooted, error) {
	err := v.locked(ctx, key, func(id string, inst *state.Instance) error {
		switch inst.State {
		case state.StateRunning:
			return headless.Errorf(headless.CodeAlreadyRunning, "vm %s is running", inst.InstanceName)
		case state.StateStopped:
		default:
			return headless.Errorf(headless.CodeBusy, "vm %s is %s", inst.InstanceName, inst.State)
		}
		cfg, err := headless.DecodeStored(inst.HeldConfig)
		if err != nil {
			return internalf("%v", err)
		}
		if given != nil {
			if given.Image != "" && given.Image != inst.Image {
				return headless.Errorf(headless.CodeInvalidConfig, "image %q differs from this vm's image %q", given.Image, inst.Image)
			}
			given.Image = inst.Image
			cfg = given
		}
		if cfg.Restricted() {
			if err := v.verifyShim(); err != nil {
				return headless.Errorf(headless.CodeFirewallUnavailable, "restricted network policy needs the firewall shim: %v", err)
			}
		}
		raw, err := json.Marshal(cfg)
		if err != nil {
			return internalf("%v", err)
		}
		inst.HeldConfig = raw
		inst.State = state.StateCreating
		inst.Failure, inst.Graceful = nil, false
		return v.launch(id, inst, cfg, true)
	})
	if err != nil {
		return nil, err
	}

	id := state.HeldProjectID(key)
	running, err := v.waitRunning(ctx, id)
	if err != nil {
		v.recordStartFailure(ctx, id, err)
		return nil, err
	}
	return bootedView(running), nil
}

// recordStartFailure leaves a failed start stopped with its failure, the clone
// kept. The supervisor normally wrote both; this covers one that died first.
func (v *vmEnv) recordStartFailure(ctx context.Context, id string, cause error) {
	v.awaitSupervisorExit(id)
	lk, err := v.lock(id)
	if err != nil {
		return
	}
	defer func() { _ = lk.Unlock() }()
	inst, err := v.reconcile(ctx, id)
	if err != nil || inst == nil || inst.Failure != nil {
		return
	}
	inst.Failure = &state.Failure{Code: string(headless.CodeOf(cause)), Message: cause.Error()}
	_ = v.store.WriteInstance(id, inst)
}

// launch writes the record and spawns its supervisor, recording the
// supervisor's identity in the same lock hold so that garbage collection never
// sees a held record it cannot attribute.
func (v *vmEnv) launch(id string, inst *state.Instance, cfg *headless.Config, start bool) error {
	if err := v.store.WriteInstance(id, inst); err != nil {
		return internalf("%v", err)
	}
	var stdin bytes.Buffer
	err := supervisor.EncodeParams(&stdin, &supervisor.Params{
		ProjectID:    id,
		InstanceName: inst.InstanceName,
		Config:       cfg.Resolved(),
		StateRoot:    v.store.Root,
		Held:         &supervisor.Held{Key: inst.Key, Start: start, ReversePorts: cfg.ReversePorts},
	})
	if err != nil {
		return internalf("%v", err)
	}
	pid, procStart, err := v.spawn.Spawn(context.Background(), v.self, []string{"_supervise"}, stdin.Bytes(), v.store.LogPath(id))
	if err != nil {
		inst.State = state.StateStopped
		inst.Failure = &state.Failure{Code: string(headless.CodeInternal), Message: err.Error()}
		_ = v.store.WriteInstance(id, inst)
		return internalf("spawn supervisor: %v", err)
	}
	// The supervisor's own claim waits on the lock this hold still has, so
	// nothing it writes can be overwritten here.
	inst.SupervisorPID, inst.SupervisorStart = pid, procStart
	if err := v.store.WriteInstance(id, inst); err != nil {
		return internalf("%v", err)
	}
	return nil
}

// waitRunning polls the record until the supervisor publishes running, or
// records the boot's failure, or dies.
func (v *vmEnv) waitRunning(ctx context.Context, id string) (*state.Instance, error) {
	deadline := v.clk.Now().Add(vmBootWait)
	for {
		inst, err := v.readShared(id)
		if err != nil {
			return nil, err
		}
		switch {
		case inst == nil:
			return nil, internalf("the vm's record disappeared while it booted")
		case inst.State == state.StateRunning:
			return inst, nil
		case inst.State == state.StateStopped:
			return nil, v.failureError(id, inst.Failure)
		case !state.Alive(inst.SupervisorPID, inst.SupervisorStart):
			return nil, v.failureError(id, &state.Failure{
				Code: string(headless.CodeBootFailed), Message: "the supervisor exited before the vm was running",
			})
		}
		if v.clk.Now().After(deadline) {
			_ = v.terminate(inst.SupervisorPID)
			return nil, v.failureError(id, &state.Failure{
				Code: string(headless.CodeBootFailed), Message: fmt.Sprintf("the vm was not running after %s", vmBootWait),
			})
		}
		if err := ctx.Err(); err != nil {
			return nil, internalf("%v", err)
		}
		v.clk.Sleep(ptcfg.CreatingPollInterval)
	}
}

// peekInstance reads a record under a short shared lock without creating
// anything, for telling held records from interactive ones.
func peekInstance(s *state.Store, id string) (*state.Instance, bool) {
	lk, err := s.TryRLock(id, ptcfg.StatusLockWait)
	if err != nil {
		return nil, false
	}
	defer func() { _ = lk.Unlock() }()
	inst, err := s.ReadInstance(id)
	return inst, err == nil && inst != nil
}

func (v *vmEnv) readShared(id string) (*state.Instance, error) {
	lk, err := v.store.RLock(id)
	if errors.Is(err, state.ErrLockBusy) {
		return nil, headless.Errorf(headless.CodeBusy, "another command holds this key's lock")
	}
	if err != nil {
		return nil, internalf("%v", err)
	}
	defer func() { _ = lk.Unlock() }()
	inst, err := v.store.ReadInstance(id)
	if err != nil {
		return nil, internalf("%v", err)
	}
	return inst, nil
}

// failureError reports a recorded failure with the supervisor log's tail,
// which is the only explanation of a boot there is.
func (v *vmEnv) failureError(id string, f *state.Failure) error {
	if f == nil {
		f = &state.Failure{Code: string(headless.CodeBootFailed), Message: "the vm stopped before it was running"}
	}
	msg := f.Message
	if tail := logTail(v.store.LogPath(id), vmLogTailLines); tail != "" {
		msg += "\nsupervisor log (tail):\n" + tail
	}
	return &headless.Error{Code: headless.Code(f.Code), Message: msg}
}

func logTail(path string, lines int) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	all := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	if len(all) > lines {
		all = all[len(all)-lines:]
	}
	return strings.Join(all, "\n")
}

// awaitSupervisorExit waits, bounded, for the key's supervisor to be gone.
func (v *vmEnv) awaitSupervisorExit(id string) bool {
	deadline := v.clk.Now().Add(vmTeardownWait)
	for {
		inst, err := v.readShared(id)
		if err != nil || inst == nil || !state.Alive(inst.SupervisorPID, inst.SupervisorStart) {
			return true
		}
		if v.clk.Now().After(deadline) {
			return false
		}
		v.clk.Sleep(ptcfg.CreatingPollInterval)
	}
}

func (v *vmEnv) stop(ctx context.Context, key string) (*vmStopped, error) {
	alreadyStopped := false
	err := v.locked(ctx, key, func(id string, inst *state.Instance) error {
		switch inst.State {
		case state.StateStopped:
			alreadyStopped = true
			return nil
		case state.StateRunning:
		default:
			return headless.Errorf(headless.CodeBusy, "vm %s is %s", inst.InstanceName, inst.State)
		}
		// reconcile left a running record only if its supervisor is alive, so
		// the PID is the supervisor's: SIGTERM is its graceful stop.
		if err := v.terminate(inst.SupervisorPID); err != nil {
			return internalf("signal supervisor %d: %v", inst.SupervisorPID, err)
		}
		inst.State = state.StateStopping
		if err := v.store.WriteInstance(id, inst); err != nil {
			return internalf("%v", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if alreadyStopped {
		return &vmStopped{Key: key, State: string(state.StateStopped), Graceful: true}, nil
	}

	id := state.HeldProjectID(key)
	if !v.awaitSupervisorExit(id) {
		return nil, internalf("the supervisor did not exit within %s", vmTeardownWait)
	}
	out := &vmStopped{Key: key, State: string(state.StateStopped)}
	err = v.locked(ctx, key, func(_ string, inst *state.Instance) error {
		if inst.State != state.StateStopped {
			return headless.Errorf(headless.CodeBusy, "vm %s is %s", inst.InstanceName, inst.State)
		}
		out.Graceful = inst.Graceful
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (v *vmEnv) delete(ctx context.Context, key string) (*vmDeleted, error) {
	if _, err := v.stop(ctx, key); err != nil {
		return nil, err
	}
	err := v.locked(ctx, key, func(id string, inst *state.Instance) error {
		if inst.State != state.StateStopped {
			return headless.Errorf(headless.CodeBusy, "vm %s is %s", inst.InstanceName, inst.State)
		}
		if err := state.ForceDeleteVM(ctx, v.tart, inst.VM()); err != nil {
			return headless.Errorf(headless.CodeTartFailed, "%v", err)
		}
		if err := v.store.RemoveProject(id); err != nil {
			return internalf("%v", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &vmDeleted{Key: key, Deleted: true}, nil
}

func (v *vmEnv) get(ctx context.Context, key string) (*vmView, error) {
	var rec *state.Instance
	err := v.locked(ctx, key, func(_ string, inst *state.Instance) error {
		rec = inst
		return nil
	})
	if err != nil {
		return nil, err
	}
	views, err := v.views(ctx, []*state.Instance{rec})
	if err != nil {
		return nil, err
	}
	return &views[0], nil
}

func (v *vmEnv) list(ctx context.Context) ([]vmView, error) {
	ids, err := v.store.ListProjectIDs()
	if err != nil {
		return nil, internalf("%v", err)
	}
	var recs []*state.Instance
	for _, id := range ids {
		inst, ok := peekInstance(v.store, id)
		if !ok || !inst.Held() {
			continue // interactive instances are never listed here
		}
		err = v.locked(ctx, inst.Key, func(_ string, inst *state.Instance) error {
			recs = append(recs, inst)
			return nil
		})
		if err != nil && headless.CodeOf(err) != headless.CodeUnknownKey {
			return nil, err
		}
	}
	views, err := v.views(ctx, recs)
	if err != nil {
		return nil, err
	}
	sort.Slice(views, func(i, j int) bool { return views[i].Key < views[j].Key })
	return views, nil
}

// views renders records. Only a record that says running costs a tart call:
// one tart get per such record, run concurrently, and a guest tart says is
// running is then probed for readiness.
func (v *vmEnv) views(ctx context.Context, recs []*state.Instance) ([]vmView, error) {
	out := make([]vmView, len(recs))
	errs := make([]error, len(recs))
	var wg sync.WaitGroup
	for i, inst := range recs {
		out[i] = view(inst)
		if out[i].State != string(state.StateRunning) {
			continue
		}
		wg.Add(1)
		go func(i int, inst *state.Instance) {
			defer wg.Done()
			vm, err := v.tart.Get(ctx, inst.VM())
			if err != nil && !errors.Is(err, tart.ErrNotFound) {
				errs[i] = err
				return
			}
			if err != nil || vm.State != tart.StateRunning {
				// The supervisor has not noticed yet; tart is the fresher witness.
				out[i].State, out[i].IP = string(state.StateStopped), nil
				out[i].Supervisor.Connected = false
				return
			}
			if inst.VMIP != "" {
				out[i].Ready = v.ready(ctx, inst.VMIP)
			}
		}(i, inst)
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return nil, headless.Errorf(headless.CodeTartFailed, "%v", err)
	}
	return out, nil
}

func view(inst *state.Instance) vmView {
	out := vmView{
		Key:       inst.Key,
		Name:      inst.InstanceName,
		Image:     inst.Image,
		State:     string(inst.State),
		CreatedAt: inst.CreatedAt,
		Failure:   inst.Failure,
		Network:   vmNetwork{Allow: []string{}},

		ReversePorts: []headless.ReversePort{},
	}
	if c := inst.Conn; c != nil {
		out.Supervisor = vmSupervisor{
			Connected:      c.Connected && inst.State == state.StateRunning,
			Reconnects:     c.Reconnects,
			LastDisconnect: c.LastDisconnect,
		}
	}
	if inst.VMIP != "" && inst.State == state.StateRunning {
		ip := inst.VMIP
		out.IP = &ip
	}
	if cfg, err := headless.DecodeStored(inst.HeldConfig); err == nil {
		out.CPU, out.Memory = cfg.CPU, cfg.Memory
		if cfg.Network != nil {
			out.Network.Policy = cfg.Network.Policy
			out.Network.Allow = append(out.Network.Allow, cfg.Network.Allow...)
		}
		out.ReversePorts = append(out.ReversePorts, cfg.ReversePorts...)
	}
	return out
}

func bootedView(inst *state.Instance) *vmBooted {
	return &vmBooted{
		Key:   inst.Key,
		Name:  inst.InstanceName,
		Image: inst.Image,
		State: string(state.StateRunning),
		IP:    inst.VMIP,
		Ready: true,
	}
}

func (v *vmEnv) version(ctx context.Context) (*vmVersion, error) {
	tv, err := v.tartVersion(ctx)
	if err != nil {
		return nil, headless.Errorf(headless.CodeTartFailed, "%v", err)
	}
	return &vmVersion{PlasticTurtle: version, Contract: headless.ContractVersion, Tart: tv}, nil
}

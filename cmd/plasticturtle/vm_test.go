package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kenkeiter/plasticturtle/internal/headless"
	"github.com/kenkeiter/plasticturtle/internal/state"
	"github.com/kenkeiter/plasticturtle/internal/supervisor"
	"github.com/kenkeiter/plasticturtle/internal/sys"
	"github.com/kenkeiter/plasticturtle/internal/tart"
)

// The vm verbs are tested against a fake supervisor: a real `sleep` process
// stands in for the supervisor's PID (state.Alive checks it for real), and a
// goroutine does to the record what the supervisor would. The supervisor's own
// held lifecycle is tested in internal/supervisor.

const vmTestImage = "base"

// fakeSup is the Spawner and terminate seam.
type fakeSup struct {
	t     *testing.T
	store *state.Store
	tart  *tart.Fake

	mu     sync.Mutex
	next   []string // per spawn: "" boots, a code fails with it, "die" crashes
	procs  map[int]*exec.Cmd
	params map[int]*supervisor.Params
}

func (f *fakeSup) Spawn(_ context.Context, _ string, _ []string, stdin []byte, logPath string) (int, uint64, error) {
	p, err := supervisor.ParseParams(bytes.NewReader(stdin))
	if err != nil {
		f.t.Errorf("spawned with bad params: %v", err)
		return 0, 0, err
	}
	cmd := exec.Command("sleep", "600")
	if err := cmd.Start(); err != nil {
		return 0, 0, err
	}
	pid := cmd.Process.Pid
	start, err := state.ProcStart(pid)
	if err != nil {
		return 0, 0, err
	}
	_ = os.WriteFile(logPath, []byte("fake supervisor: booting "+p.InstanceName+"\n"), 0o600)

	f.mu.Lock()
	mode := ""
	if len(f.next) > 0 {
		mode, f.next = f.next[0], f.next[1:]
	}
	f.procs[pid], f.params[pid] = cmd, p
	f.mu.Unlock()

	go f.boot(p, pid, mode)
	return pid, start, nil
}

// boot runs once the spawning verb has released the lock, as the real
// supervisor's claim does.
func (f *fakeSup) boot(p *supervisor.Params, pid int, mode string) {
	ctx := context.Background()
	if mode == "die" {
		f.kill(pid)
		return
	}
	f.update(p.ProjectID, func(inst *state.Instance) {
		if mode != "" {
			inst.State = state.StateStopped
			inst.Failure = &state.Failure{Code: mode, Message: "fake boot failure"}
			return
		}
		if !p.Held.Start {
			if err := f.tart.Clone(ctx, p.Config.Image, p.InstanceName); err != nil {
				f.t.Errorf("clone: %v", err)
			}
		}
		if _, err := f.tart.Run(ctx, p.InstanceName, tart.RunOpts{}); err != nil {
			f.t.Errorf("run: %v", err)
		}
		inst.State, inst.VMIP = state.StateRunning, "192.168.64.20"
		inst.Conn = &state.SupervisorConn{Connected: true}
	})
	if mode != "" {
		f.kill(pid)
	}
}

// terminate is the supervisor's graceful SIGTERM teardown.
func (f *fakeSup) terminate(pid int) error {
	f.mu.Lock()
	p := f.params[pid]
	f.mu.Unlock()
	if p == nil {
		return errors.New("no such fake supervisor")
	}
	go func() {
		_ = f.tart.Stop(context.Background(), p.InstanceName, false)
		f.update(p.ProjectID, func(inst *state.Instance) {
			inst.State, inst.VMIP, inst.Graceful = state.StateStopped, "", true
		})
		f.kill(pid)
	}()
	return nil
}

func (f *fakeSup) update(id string, fn func(*state.Instance)) {
	lk, err := f.store.Lock(id)
	if err != nil {
		f.t.Errorf("fake supervisor lock: %v", err)
		return
	}
	defer func() { _ = lk.Unlock() }()
	inst, err := f.store.ReadInstance(id)
	if err != nil || inst == nil {
		f.t.Errorf("fake supervisor read: %v %v", inst, err)
		return
	}
	fn(inst)
	if err := f.store.WriteInstance(id, inst); err != nil {
		f.t.Errorf("fake supervisor write: %v", err)
	}
}

func (f *fakeSup) kill(pid int) {
	f.mu.Lock()
	cmd := f.procs[pid]
	f.mu.Unlock()
	if cmd != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}
}

// fastClock polls without waiting out the real intervals.
type fastClock struct{ sys.Clock }

func (fastClock) Sleep(time.Duration) { time.Sleep(time.Millisecond) }

type vmWorld struct {
	t    *testing.T
	e    *env
	v    *vmEnv
	fake *tart.Fake
	sup  *fakeSup
}

func newVMWorld(t *testing.T) *vmWorld {
	t.Helper()
	e := testEnv(t)
	fake := tart.NewFake(vmTestImage)
	e.Tart = fake
	sup := &fakeSup{t: t, store: e.Store, tart: fake, procs: map[int]*exec.Cmd{}, params: map[int]*supervisor.Params{}}
	t.Cleanup(func() {
		sup.mu.Lock()
		defer sup.mu.Unlock()
		for _, c := range sup.procs {
			_ = c.Process.Kill()
		}
	})
	v := &vmEnv{
		store:       e.Store,
		tart:        fake,
		spawn:       sup,
		self:        "/nonexistent/pt",
		clk:         fastClock{sys.RealClock()},
		ready:       func(context.Context, string) bool { return true },
		terminate:   sup.terminate,
		verifyShim:  func() error { return nil },
		tartVersion: func(context.Context) (string, error) { return "2.41.1", nil },
	}
	prev := newVMEnv
	newVMEnv = func() (*vmEnv, error) { return v, nil }
	t.Cleanup(func() { newVMEnv = prev })
	return &vmWorld{t: t, e: e, v: v, fake: fake, sup: sup}
}

// vm runs `plasticturtle vm <args> --json` and decodes its single document.
func (w *vmWorld) vm(stdin string, args ...string) (map[string]any, int) {
	w.t.Helper()
	raw, code := w.vmRaw(stdin, append(args, "--json")...)
	dec := json.NewDecoder(strings.NewReader(raw))
	var doc map[string]any
	if err := dec.Decode(&doc); err != nil {
		w.t.Fatalf("vm %v: stdout is not one JSON object: %v\n%s", args, err, raw)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		w.t.Fatalf("vm %v: more than one document on stdout:\n%s", args, raw)
	}
	return doc, code
}

func (w *vmWorld) vmRaw(stdin string, args ...string) (string, int) {
	w.t.Helper()
	exitStatus = 0
	defer func() { exitStatus = 0; global = globalFlags{} }()
	root := newRootCmd()
	root.SetArgs(append([]string{"vm"}, args...))
	root.SetIn(strings.NewReader(stdin))
	var out, errOut bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&errOut)
	if err := root.Execute(); err != nil {
		w.t.Fatalf("vm %v: Execute returned %v (cobra must not handle vm errors)", args, err)
	}
	return out.String(), exitStatus
}

// wantCode asserts an error envelope with the given code.
func (w *vmWorld) wantCode(code headless.Code, stdin string, args ...string) map[string]any {
	w.t.Helper()
	doc, exit := w.vm(stdin, args...)
	e, _ := doc["error"].(map[string]any)
	if exit != 1 || e == nil || e["code"] != string(code) {
		w.t.Errorf("vm %v = exit %d %v, want exit 1 and code %s", args, exit, doc, code)
	}
	return e
}

func (w *vmWorld) wantOK(stdin string, args ...string) map[string]any {
	w.t.Helper()
	doc, exit := w.vm(stdin, args...)
	if exit != 0 || doc["error"] != nil {
		w.t.Fatalf("vm %v = exit %d %v, want success", args, exit, doc)
	}
	return doc
}

func (w *vmWorld) record(key string) *state.Instance {
	w.t.Helper()
	inst, err := w.e.Store.ReadInstance(state.HeldProjectID(key))
	if err != nil {
		w.t.Fatal(err)
	}
	return inst
}

const openCfg = `{"image":"base","cpu":2,"memory":4096,"network":{"policy":"restricted","allow":["github.com"]}}`

func TestVMLifecycle(t *testing.T) {
	w := newVMWorld(t)

	got := w.wantOK(openCfg, "create", "--key", "owner/1", "--config", "-")
	name, _ := got["name"].(string)
	if !state.HeldInstanceNamePattern.MatchString(name) {
		t.Errorf("name = %q, want pth-<16hex>-<8hex>", name)
	}
	want := map[string]any{"key": "owner/1", "name": name, "image": "base", "state": "running", "ip": "192.168.64.20", "ready": true}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("create = %v, want %v", got, want)
	}

	g := w.wantOK("", "get", "--key", "owner/1")
	if g["state"] != "running" || g["ready"] != true || g["cpu"] != 2.0 || g["memory"] != 4096.0 || g["failure"] != nil {
		t.Errorf("get = %v", g)
	}
	if n := g["network"].(map[string]any); n["policy"] != "restricted" || !reflect.DeepEqual(n["allow"], []any{"github.com"}) {
		t.Errorf("get network = %v", n)
	}
	for _, k := range []string{"key", "name", "image", "state", "ready", "ip", "cpu", "memory", "network", "created_at", "failure", "reverse_ports", "supervisor"} {
		if _, ok := g[k]; !ok {
			t.Errorf("get lacks %q", k)
		}
	}

	if s := w.wantOK("", "stop", "--key", "owner/1"); !reflect.DeepEqual(s, map[string]any{"key": "owner/1", "state": "stopped", "graceful": true}) {
		t.Errorf("stop = %v", s)
	}
	if g := w.wantOK("", "get", "--key", "owner/1"); g["state"] != "stopped" || g["ready"] != false || g["ip"] != nil {
		t.Errorf("get after stop = %v", g)
	}
	if s := w.wantOK("", "stop", "--key", "owner/1"); s["graceful"] != true {
		t.Errorf("stopping a stopped vm = %v", s)
	}
	if !reflect.DeepEqual(w.fake.Existing(), []string{"base", name}) {
		t.Errorf("vms after stop = %v, want the clone kept", w.fake.Existing())
	}

	if s := w.wantOK("", "start", "--key", "owner/1"); s["state"] != "running" || s["name"] != name {
		t.Errorf("start = %v", s)
	}
	w.wantCode(headless.CodeAlreadyRunning, "", "start", "--key", "owner/1")
	w.wantCode(headless.CodeAlreadyExists, openCfg, "create", "--key", "owner/1", "--config", "-")

	if d := w.wantOK("", "delete", "--key", "owner/1"); !reflect.DeepEqual(d, map[string]any{"key": "owner/1", "deleted": true}) {
		t.Errorf("delete = %v", d)
	}
	if !reflect.DeepEqual(w.fake.Existing(), []string{"base"}) {
		t.Errorf("vms after delete = %v", w.fake.Existing())
	}
	if _, err := os.Stat(w.e.Store.ProjectDir(state.HeldProjectID("owner/1"))); !os.IsNotExist(err) {
		t.Errorf("state dir after delete: %v", err)
	}
	w.wantCode(headless.CodeUnknownKey, "", "get", "--key", "owner/1")
}

func TestVMCreateFailureLeavesNothing(t *testing.T) {
	for _, code := range []headless.Code{headless.CodeVMLimit, headless.CodeFirewallRefused, headless.CodeBootFailed} {
		t.Run(string(code), func(t *testing.T) {
			w := newVMWorld(t)
			w.sup.next = []string{string(code)}
			e := w.wantCode(code, openCfg, "create", "--key", "k", "--config", "-")
			if msg, _ := e["message"].(string); !strings.Contains(msg, "fake supervisor: booting") {
				t.Errorf("message lacks the supervisor log tail: %q", msg)
			}
			if r := w.record("k"); r != nil {
				t.Errorf("record survived a failed create: %+v", r)
			}
			if !reflect.DeepEqual(w.fake.Existing(), []string{"base"}) {
				t.Errorf("vms = %v", w.fake.Existing())
			}
			w.wantOK(openCfg, "create", "--key", "k", "--config", "-") // retryable
		})
	}
}

func TestVMCreateSupervisorCrash(t *testing.T) {
	w := newVMWorld(t)
	w.sup.next = []string{"die"}
	w.wantCode(headless.CodeBootFailed, openCfg, "create", "--key", "k", "--config", "-")
	if r := w.record("k"); r != nil {
		t.Errorf("record survived: %+v", r)
	}
}

func TestVMStartFailureKeepsClone(t *testing.T) {
	w := newVMWorld(t)
	w.wantOK(openCfg, "create", "--key", "k", "--config", "-")
	w.wantOK("", "stop", "--key", "k")
	w.sup.next = []string{string(headless.CodeVMLimit)}
	w.wantCode(headless.CodeVMLimit, "", "start", "--key", "k")

	g := w.wantOK("", "get", "--key", "k")
	if f, _ := g["failure"].(map[string]any); g["state"] != "stopped" || f == nil || f["code"] != "vm_limit" {
		t.Errorf("get after failed start = %v", g)
	}
	if len(w.fake.Existing()) != 2 {
		t.Errorf("clone not kept: %v", w.fake.Existing())
	}
	// A good start clears the failure.
	w.wantOK("", "start", "--key", "k")
	if g := w.wantOK("", "get", "--key", "k"); g["failure"] != nil {
		t.Errorf("failure survived a successful start: %v", g)
	}
}

func TestVMReversePorts(t *testing.T) {
	w := newVMWorld(t)
	w.wantCode(headless.CodeInvalidConfig, `{"image":"base","network":{"policy":"open"},"reverse_ports":[{"vm_port":80,"host_port":8080}]}`,
		"create", "--key", "k", "--config", "-")

	w.wantOK(`{"image":"base","network":{"policy":"open"},"reverse_ports":[{"vm_port":7070,"host_port":8080}]}`, "create", "--key", "k", "--config", "-")
	w.sup.mu.Lock()
	var sent []headless.ReversePort
	for _, p := range w.sup.params {
		sent = p.Held.ReversePorts
	}
	w.sup.mu.Unlock()
	if want := []headless.ReversePort{{VMPort: 7070, HostPort: 8080}}; !reflect.DeepEqual(sent, want) {
		t.Errorf("supervisor got reverse ports %v, want %v", sent, want)
	}

	g := w.wantOK("", "get", "--key", "k")
	if want := []any{map[string]any{"vm_port": 7070.0, "host_port": 8080.0}}; !reflect.DeepEqual(g["reverse_ports"], want) {
		t.Errorf("get reverse_ports = %v, want %v", g["reverse_ports"], want)
	}
	if want := map[string]any{"connected": true, "reconnects": 0.0, "last_disconnect": nil}; !reflect.DeepEqual(g["supervisor"], want) {
		t.Errorf("get supervisor = %v, want %v", g["supervisor"], want)
	}

	w.wantOK("", "stop", "--key", "k")
	if g := w.wantOK("", "get", "--key", "k"); g["supervisor"].(map[string]any)["connected"] != false {
		t.Errorf("supervisor after stop = %v, want not connected", g["supervisor"])
	}
}

func TestVMStartConfig(t *testing.T) {
	w := newVMWorld(t)
	w.wantOK(openCfg, "create", "--key", "k", "--config", "-")
	w.wantOK("", "stop", "--key", "k")
	w.wantCode(headless.CodeInvalidConfig, `{"image":"other","network":{"policy":"open"}}`, "start", "--key", "k", "--config", "-")
	w.wantOK(`{"cpu":3,"network":{"policy":"open"}}`, "start", "--key", "k", "--config", "-")
	g := w.wantOK("", "get", "--key", "k")
	if g["cpu"] != 3.0 || g["memory"] != nil || g["image"] != "base" || g["network"].(map[string]any)["policy"] != "open" {
		t.Errorf("get after start --config = %v", g)
	}
}

func TestVMErrorCodes(t *testing.T) {
	w := newVMWorld(t)
	w.wantCode(headless.CodeUsage, "", "get")
	// --json ahead of the bad flag; behind it, jsonOutput's os.Args scan is
	// what catches it, which a test binary's own argv cannot exercise.
	if raw, code := w.vmRaw("", "get", "--json", "--bogus"); code != 1 || !strings.Contains(raw, `"code":"usage"`) {
		t.Errorf("unknown flag = exit %d %q", code, raw)
	}
	w.wantCode(headless.CodeUsage, "", "get", "--key", "k", "extra")
	w.wantCode(headless.CodeUsage, "", "frobnicate")
	w.wantCode(headless.CodeUsage, openCfg, "create", "--key", "k")
	w.wantCode(headless.CodeUsage, openCfg, "create", "--key", "k", "--config", "file.json")
	w.wantCode(headless.CodeInvalidArgument, "", "get", "--key", "bad\nkey")
	w.wantCode(headless.CodeInvalidArgument, "", "get", "--key", strings.Repeat("k", 257))
	w.wantCode(headless.CodeInvalidConfig, `{"image":"base"}`, "create", "--key", "k", "--config", "-")
	w.wantCode(headless.CodeInvalidConfig, `not json`, "create", "--key", "k", "--config", "-")
	w.wantCode(headless.CodeUnknownKey, "", "stop", "--key", "nobody")
	w.wantCode(headless.CodeUnknownKey, "", "start", "--key", "nobody")
	w.wantCode(headless.CodeUnknownKey, "", "delete", "--key", "nobody")
	w.wantCode(headless.CodeImageNotFound, `{"image":"missing","network":{"policy":"open"}}`, "create", "--key", "k", "--config", "-")

	w.fake.SetRunning(vmTestImage, true)
	w.wantCode(headless.CodeImageInUse, openCfg, "create", "--key", "k", "--config", "-")
	w.fake.SetRunning(vmTestImage, false)

	w.v.verifyShim = func() error { return errors.New("shim not installed") }
	w.wantCode(headless.CodeFirewallUnavailable, openCfg, "create", "--key", "k", "--config", "-")
	w.v.verifyShim = func() error { return nil }

	w.fake.FailNext("List", errors.New("tart exploded"))
	w.wantCode(headless.CodeTartFailed, openCfg, "create", "--key", "k", "--config", "-")

	// A record mid-boot under a live supervisor is busy to everyone else.
	pid, start, err := state.Self()
	if err != nil {
		t.Fatal(err)
	}
	id := state.HeldProjectID("booting")
	if err := w.e.Store.WriteInstance(id, &state.Instance{
		InstanceName: "pth-" + id + "-00000000", Lifecycle: state.LifecycleHeld, Key: "booting",
		State: state.StateCreating, SupervisorPID: pid, SupervisorStart: start, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	w.wantCode(headless.CodeBusy, "", "stop", "--key", "booting")
	w.wantCode(headless.CodeBusy, "", "start", "--key", "booting")

	prev := newVMEnv
	newVMEnv = func() (*vmEnv, error) { return nil, errors.New("no state root") }
	w.wantCode(headless.CodeInternal, "", "list")
	newVMEnv = prev
}

func TestVMHumanOutputWithoutJSON(t *testing.T) {
	w := newVMWorld(t)
	out, code := w.vmRaw("", "get")
	if code != 1 || out != "" {
		t.Errorf("non-json error: exit %d, stdout %q; want exit 1 and nothing on stdout", code, out)
	}
	out, code = w.vmRaw("", "version")
	if code != 0 || !strings.Contains(out, "contract:") {
		t.Errorf("non-json version: exit %d %q", code, out)
	}
}

func TestVMVersion(t *testing.T) {
	w := newVMWorld(t)
	got := w.wantOK("", "version")
	if !reflect.DeepEqual(got, map[string]any{"plasticturtle": version, "contract": 1.0, "tart": "2.41.1"}) {
		t.Errorf("version = %v", got)
	}
}

func TestVMListIsSortedAndOmitsInteractive(t *testing.T) {
	w := newVMWorld(t)
	withInstance(t, w.e, newProject(t, sampleConfig), time.Now())
	w.wantOK(openCfg, "create", "--key", "zeta", "--config", "-")
	w.wantOK(openCfg, "create", "--key", "alpha", "--config", "-")

	raw, code := w.vmRaw("", "list", "--json")
	var rows []vmView
	if err := json.Unmarshal([]byte(raw), &rows); code != 0 || err != nil {
		t.Fatalf("list: exit %d, %v\n%s", code, err, raw)
	}
	if len(rows) != 2 || rows[0].Key != "alpha" || rows[1].Key != "zeta" {
		t.Errorf("list = %+v, want alpha then zeta", rows)
	}
}

// The GC invariants seen from the interactive side: `plasticturtle list`
// never shows a held vm and its GC never deletes one, stopped or running.
func TestHeldVMsSurviveInteractiveList(t *testing.T) {
	w := newVMWorld(t)
	w.wantOK(openCfg, "create", "--key", "stopped", "--config", "-")
	w.wantOK("", "stop", "--key", "stopped")
	w.wantOK(openCfg, "create", "--key", "orphaned", "--config", "-")
	// The running vm's supervisor dies without stopping it.
	orphan := w.record("orphaned")
	w.sup.kill(orphan.SupervisorPID)

	var out bytes.Buffer
	if err := runList(w.e, &out, true); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(out.String()) != "[]" {
		t.Errorf("interactive list shows held vms: %s", out.String())
	}
	if len(w.fake.Existing()) != 3 {
		t.Errorf("vms after interactive GC = %v, want both held clones kept", w.fake.Existing())
	}
	if r := w.record("orphaned"); r == nil || r.State != state.StateStopped {
		t.Errorf("unsupervised running held vm = %+v, want stopped", r)
	}
	if r := w.record("stopped"); r == nil || r.State != state.StateStopped {
		t.Errorf("stopped held vm = %+v", r)
	}
	if g := w.wantOK("", "get", "--key", "orphaned"); g["state"] != "stopped" {
		t.Errorf("get = %v", g)
	}
}

// Only create lists tart's VMs. tart list sizes every disk, so a verb that
// listed would cost a fraction of a second per VM on the host; the others ask
// tart get about the one VM they name, or nothing at all.
func TestVMVerbsNeverListTart(t *testing.T) {
	w := newVMWorld(t)
	w.wantOK(openCfg, "create", "--key", "up", "--config", "-")
	w.wantOK(openCfg, "create", "--key", "down", "--config", "-")
	w.wantOK("", "stop", "--key", "down")

	listed := errors.New("a vm verb listed tart")
	w.fake.FailNext("List", listed)
	if g := w.wantOK("", "get", "--key", "up"); g["state"] != "running" {
		t.Errorf("get running = %v", g)
	}
	if g := w.wantOK("", "get", "--key", "down"); g["state"] != "stopped" {
		t.Errorf("get stopped = %v", g)
	}
	raw, code := w.vmRaw("", "list", "--json")
	var rows []vmView
	if err := json.Unmarshal([]byte(raw), &rows); code != 0 || err != nil {
		t.Fatalf("list: exit %d, %v\n%s", code, err, raw)
	}
	if len(rows) != 2 || rows[0].State != "stopped" || rows[1].State != "running" {
		t.Errorf("list = %+v", rows)
	}
	w.wantOK("", "stop", "--key", "up")
	w.wantOK("", "delete", "--key", "up")
	w.wantOK("", "delete", "--key", "down")
	if _, err := w.fake.List(context.Background()); !errors.Is(err, listed) {
		t.Fatalf("the armed List failure was consumed by a vm verb (List = %v)", err)
	}
}

// A running record is rendered from tart get: a failure is tart_failed, never
// a stopped vm, and a vm tart no longer runs is stopped.
func TestVMRunningRecordFollowsTartGet(t *testing.T) {
	w := newVMWorld(t)
	w.wantOK(openCfg, "create", "--key", "up", "--config", "-")

	w.fake.FailNext("Get", errors.New("tart exploded"))
	w.wantCode(headless.CodeTartFailed, "", "get", "--key", "up")
	w.fake.FailNext("Get", errors.New("tart exploded"))
	w.wantCode(headless.CodeTartFailed, "", "list")

	w.fake.SetRunning(w.record("up").VM(), false)
	if g := w.wantOK("", "get", "--key", "up"); g["state"] != "stopped" || g["ip"] != nil || g["ready"] != false {
		t.Errorf("get of a vm tart no longer runs = %v", g)
	}
}

// A stopped record whose clone vanished behind plasticturtle's back names no
// vm: every verb on the key answers unknown_key and the key can be created anew.
func TestVMStoppedRecordWithoutCloneIsUnknown(t *testing.T) {
	w := newVMWorld(t)
	ctx := context.Background()
	w.wantOK(openCfg, "create", "--key", "gone", "--config", "-")
	w.wantOK("", "stop", "--key", "gone")
	w.wantOK(openCfg, "create", "--key", "kept", "--config", "-")
	w.wantOK("", "stop", "--key", "kept")
	if err := w.fake.Delete(ctx, w.record("gone").VM()); err != nil {
		t.Fatal(err)
	}

	// A tart failure is not evidence the clone is gone.
	w.fake.FailNext("Get", errors.New("tart exploded"))
	w.wantCode(headless.CodeTartFailed, "", "get", "--key", "gone")
	if w.record("gone") == nil {
		t.Fatal("record dropped on a tart get failure")
	}

	for _, verb := range []string{"get", "start", "delete"} {
		w.wantCode(headless.CodeUnknownKey, "", verb, "--key", "gone")
	}
	if _, err := os.Stat(w.e.Store.ProjectDir(state.HeldProjectID("gone"))); !os.IsNotExist(err) {
		t.Errorf("state dir of the dropped key: %v", err)
	}
	raw, code := w.vmRaw("", "list", "--json")
	var rows []vmView
	if err := json.Unmarshal([]byte(raw), &rows); code != 0 || err != nil {
		t.Fatalf("list: exit %d, %v\n%s", code, err, raw)
	}
	if len(rows) != 1 || rows[0].Key != "kept" || rows[0].State != "stopped" {
		t.Errorf("list = %+v, want only the stopped vm whose clone exists", rows)
	}

	// Dropped again by create's own reconcile, then created afresh.
	w.wantOK("", "stop", "--key", "kept")
	if err := w.fake.Delete(ctx, w.record("kept").VM()); err != nil {
		t.Fatal(err)
	}
	if c := w.wantOK(openCfg, "create", "--key", "kept", "--config", "-"); c["state"] != "running" {
		t.Errorf("create over a dropped record = %v", c)
	}
	w.wantOK(openCfg, "create", "--key", "gone", "--config", "-")
}

// A record mid-create has no clone yet; it is the booting supervisor's, not
// a vanished vm.
func TestVMCreatingRecordWithoutCloneIsKept(t *testing.T) {
	w := newVMWorld(t)
	pid, start, err := state.Self()
	if err != nil {
		t.Fatal(err)
	}
	id := state.HeldProjectID("booting")
	if err := w.e.Store.WriteInstance(id, &state.Instance{
		InstanceName: "pth-" + id + "-00000000", Lifecycle: state.LifecycleHeld, Key: "booting",
		State: state.StateCreating, SupervisorPID: pid, SupervisorStart: start, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	if g := w.wantOK("", "get", "--key", "booting"); g["state"] != "creating" {
		t.Errorf("get = %v", g)
	}
	if w.record("booting") == nil {
		t.Error("creating record dropped")
	}
}

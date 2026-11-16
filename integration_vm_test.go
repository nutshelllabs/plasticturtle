//go:build integration

package integration

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// Held (headless) VMs against a real guest. Run with
//
//	PT_TEST_IMAGE=<image> go test -count=1 -tags integration -run HeldVM -timeout 30m .
//
// PT_TEST_IMAGE defaults to ghcr.io/cirruslabs/macos-golden-gate-base:latest,
// which must already be pulled. The restricted-network case also needs the
// firewall shim installed (`plasticturtle setup`) in the default state root;
// it is linked into the test's own state root.

const defaultHeldImage = "ghcr.io/cirruslabs/macos-golden-gate-base:latest"

type heldWorld struct {
	t     *testing.T
	bin   string
	state string
	image string
	keys  []string
}

func newHeldWorld(t *testing.T) *heldWorld {
	t.Helper()
	image := os.Getenv("PT_TEST_IMAGE")
	if image == "" {
		image = defaultHeldImage
	}
	if _, err := exec.LookPath("tart"); err != nil {
		t.Skip("tart is not installed")
	}
	out, err := exec.Command("tart", "list", "--format", "json").Output()
	var vms []struct{ Name string }
	_ = json.Unmarshal(out, &vms)
	pulled := false
	for _, vm := range vms {
		pulled = pulled || vm.Name == image
	}
	if err != nil || !pulled {
		t.Skipf("%s is not pulled", image)
	}
	w := &heldWorld{t: t, bin: buildHeldPT(t), state: t.TempDir(), image: image}
	t.Cleanup(w.cleanup)
	return w
}

// linkShim makes the installed firewall shim visible from this world's state
// root. A symlink keeps the target's root ownership and setuid bit.
func (w *heldWorld) linkShim() {
	w.t.Helper()
	home, _ := os.UserHomeDir()
	shim := filepath.Join(home, ".local", "state", "plasticturtle", "firewall", "softnet")
	if _, err := os.Stat(shim); err != nil {
		w.t.Skipf("firewall shim not installed (%v); run plasticturtle setup", err)
	}
	dir := filepath.Join(w.state, "plasticturtle", "firewall")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		w.t.Fatal(err)
	}
	if err := os.Symlink(shim, filepath.Join(dir, "softnet")); err != nil {
		w.t.Fatal(err)
	}
}

// vm runs `plasticturtle vm <args> --json` and decodes its one document.
func (w *heldWorld) vm(stdin string, args ...string) (map[string]any, int) {
	w.t.Helper()
	start := time.Now()
	c := exec.Command(w.bin, append(append([]string{"vm"}, args...), "--json")...)
	c.Env = append(os.Environ(), "XDG_STATE_HOME="+w.state)
	c.Stdin = strings.NewReader(stdin)
	var out, errOut bytes.Buffer
	c.Stdout, c.Stderr = &out, &errOut
	code := 0
	if err := c.Run(); err != nil {
		ee, ok := err.(*exec.ExitError)
		if !ok {
			w.t.Fatalf("vm %v: %v", args, err)
		}
		code = ee.ExitCode()
	}
	var doc map[string]any
	if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
		w.t.Fatalf("vm %v: stdout is not one JSON object (%v):\n%s\nstderr:\n%s", args, err, out.String(), errOut.String())
	}
	w.t.Logf("vm %s → exit %d in %s: %s", strings.Join(args, " "), code, time.Since(start).Round(100*time.Millisecond), strings.TrimSpace(out.String()))
	return doc, code
}

func (w *heldWorld) ok(stdin string, args ...string) map[string]any {
	w.t.Helper()
	doc, code := w.vm(stdin, args...)
	if code != 0 {
		w.t.Fatalf("vm %v failed: %v", args, doc)
	}
	return doc
}

func (w *heldWorld) create(key, cfg string) map[string]any {
	w.t.Helper()
	w.keys = append(w.keys, key)
	return w.ok(cfg, "create", "--key", key, "--config", "-")
}

// heldClones lists this world's held clones by the names its records give.
func (w *heldWorld) heldClones() []string {
	out, err := exec.Command("tart", "list", "--format", "json").Output()
	if err != nil {
		return nil
	}
	var vms []struct{ Name string }
	_ = json.Unmarshal(out, &vms)
	var names []string
	for _, vm := range vms {
		if strings.HasPrefix(vm.Name, "pth-") && w.ownsClone(vm.Name) {
			names = append(names, vm.Name)
		}
	}
	return names
}

func (w *heldWorld) ownsClone(name string) bool {
	matches, _ := filepath.Glob(filepath.Join(w.state, "plasticturtle", "instances", "*", "instance.json"))
	for _, m := range matches {
		if b, err := os.ReadFile(m); err == nil && strings.Contains(string(b), name) {
			return true
		}
	}
	return false
}

// cleanup deletes every key this world created, then fails on any leftover.
func (w *heldWorld) cleanup() {
	for _, k := range w.keys {
		c := exec.Command(w.bin, "vm", "delete", "--key", k, "--json")
		c.Env = append(os.Environ(), "XDG_STATE_HOME="+w.state)
		_ = c.Run()
	}
	if left := w.heldClones(); len(left) > 0 {
		w.t.Errorf("held clones left behind: %v", left)
		for _, n := range left {
			_ = exec.Command("tart", "stop", n, "--timeout", "0").Run()
			_ = exec.Command("tart", "delete", n).Run()
		}
	}
	if w.t.Failed() {
		logs, _ := filepath.Glob(filepath.Join(w.state, "plasticturtle", "instances", "*", "supervisor.log"))
		for _, l := range logs {
			b, _ := os.ReadFile(l)
			w.t.Logf("%s:\n%s", l, b)
		}
	}
}

// TestHeldVMLifecycle runs create → get → stop → get → start → get → delete,
// once under each network policy. The restricted case needs the shim.
func TestHeldVMLifecycle(t *testing.T) {
	for _, policy := range []string{"open", "restricted"} {
		t.Run(policy, func(t *testing.T) {
			w := newHeldWorld(t)
			network := `{"policy":"open"}`
			if policy == "restricted" {
				w.linkShim()
				network = `{"policy":"restricted","allow":["github.com"]}`
			}
			heldLifecycle(t, w, `{"image":"`+w.image+`","network":`+network+`}`)
		})
	}
}

func heldLifecycle(t *testing.T, w *heldWorld, cfg string) {
	key := "it/lifecycle"
	c := w.create(key, cfg)
	if c["state"] != "running" || c["ready"] != true {
		t.Fatalf("create = %v", c)
	}
	if g := w.ok("", "get", "--key", key); g["state"] != "running" || g["ready"] != true {
		t.Fatalf("get after create = %v", g)
	}
	if s := w.ok("", "stop", "--key", key); s["graceful"] != true {
		t.Errorf("stop = %v, want graceful", s)
	}
	if g := w.ok("", "get", "--key", key); g["state"] != "stopped" || g["ready"] != false {
		t.Errorf("get after stop = %v", g)
	}
	if len(w.heldClones()) != 1 {
		t.Errorf("clone not kept across stop: %v", w.heldClones())
	}
	if s := w.ok("", "start", "--key", key); s["state"] != "running" {
		t.Errorf("start = %v", s)
	}
	if g := w.ok("", "get", "--key", key); g["state"] != "running" || g["ready"] != true {
		t.Errorf("get after start = %v", g)
	}
	if d := w.ok("", "delete", "--key", key); d["deleted"] != true {
		t.Errorf("delete = %v", d)
	}
	if left := w.heldClones(); len(left) != 0 {
		t.Errorf("clones after delete: %v", left)
	}
}

func TestHeldVMLimit(t *testing.T) {
	w := newHeldWorld(t)
	cfg := `{"image":"` + w.image + `","cpu":2,"memory":4096,"network":{"policy":"open"}}`

	var wg sync.WaitGroup
	for _, k := range []string{"it/a", "it/b"} {
		w.keys = append(w.keys, k)
		wg.Add(1)
		go func(k string) {
			defer wg.Done()
			if doc, code := w.vm(cfg, "create", "--key", k, "--config", "-"); code != 0 {
				t.Errorf("create %s: %v", k, doc)
			}
		}(k)
	}
	wg.Wait()
	if t.Failed() {
		return
	}

	w.keys = append(w.keys, "it/c")
	doc, code := w.vm(cfg, "create", "--key", "it/c", "--config", "-")
	e, _ := doc["error"].(map[string]any)
	if code != 1 || e == nil || e["code"] != "vm_limit" {
		t.Errorf("third create = exit %d %v, want vm_limit", code, doc)
	}
	if doc, _ := w.vm("", "get", "--key", "it/c"); doc["error"] == nil || doc["error"].(map[string]any)["code"] != "unknown_key" {
		t.Errorf("third key after vm_limit = %v, want unknown_key", doc)
	}
	if n := len(w.heldClones()); n != 2 {
		t.Errorf("held clones = %d, want only the two running ones", n)
	}
	for _, k := range []string{"it/a", "it/b"} {
		if g := w.ok("", "get", "--key", k); g["state"] != "running" || g["ready"] != true {
			t.Errorf("%s after the refused third = %v", k, g)
		}
	}
}

func buildHeldPT(t *testing.T) string {
	t.Helper()
	heldBinOnce.Do(func() {
		dir, err := os.MkdirTemp("", "pt-held-integration")
		if err != nil {
			heldBinErr = err
			return
		}
		heldBin = filepath.Join(dir, "plasticturtle")
		if out, err := exec.Command("go", "build", "-o", heldBin, "./cmd/plasticturtle").CombinedOutput(); err != nil {
			heldBinErr = err
			t.Logf("%s", out)
		}
	})
	if heldBinErr != nil {
		t.Fatal(heldBinErr)
	}
	return heldBin
}

var (
	heldBinOnce sync.Once
	heldBin     string
	heldBinErr  error
)

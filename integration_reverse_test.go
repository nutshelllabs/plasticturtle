//go:build integration

package integration

import (
	"fmt"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

// reverse_ports against a real guest. Run with
//
//	go test -count=1 -tags integration -run HeldVMReversePorts -timeout 30m -v .

const reverseVMPort = 18080

// hostStub serves "pong" on a host loopback port.
func hostStub(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("pong"))
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return ln.Addr().(*net.TCPAddr).Port
}

// guestCurl fetches the guest's end of the reverse forward from inside the
// guest and reports whether the host stub answered.
func guestCurl(w *heldWorld, key string) bool {
	o := w.exec(nil, "--key", key, "--", "curl", "-s", "--max-time", "3", fmt.Sprintf("http://127.0.0.1:%d/", reverseVMPort))
	return o.exit == 0 && string(o.stdout) == "pong"
}

// awaitCurl polls guestCurl until it succeeds, returning how long it took.
func awaitCurl(t *testing.T, w *heldWorld, key string, limit time.Duration) time.Duration {
	t.Helper()
	start := time.Now()
	for !guestCurl(w, key) {
		if time.Since(start) > limit {
			t.Fatalf("reverse port did not answer within %s", limit)
		}
		time.Sleep(250 * time.Millisecond)
	}
	return time.Since(start)
}

func TestHeldVMReversePorts(t *testing.T) {
	w := newHeldWorld(t)
	stub := hostStub(t)
	key := "it/reverse"
	cfg := fmt.Sprintf(`{"image":%q,"network":{"policy":"open"},"reverse_ports":[{"vm_port":%d,"host_port":%d}]}`, w.image, reverseVMPort, stub)
	w.create(key, cfg)

	if !guestCurl(w, key) {
		t.Fatal("guest curl through the reverse port did not reach the host stub")
	}
	g := w.ok("", "get", "--key", key)
	sup, _ := g["supervisor"].(map[string]any)
	if sup["connected"] != true || sup["reconnects"] != 0.0 {
		t.Errorf("supervisor after create = %v", sup)
	}
	rp, _ := g["reverse_ports"].([]any)
	if len(rp) != 1 {
		t.Errorf("reverse_ports = %v", g["reverse_ports"])
	}

	// Kill the sshd-session that owns the guest listener: the supervisor's
	// own connection. It must come back by itself.
	kill := w.exec(nil, "--key", key, "--", "sh", "-c",
		fmt.Sprintf("pid=$(lsof -t -iTCP:%d -sTCP:LISTEN) && echo $pid && sudo -n kill $pid", reverseVMPort))
	if kill.exit != 0 {
		t.Fatalf("killing the listener's sshd-session: exit %d, stderr %s", kill.exit, kill.stderr)
	}
	t.Logf("killed sshd-session pid %s", strings.TrimSpace(string(kill.stdout)))
	took := awaitCurl(t, w, key, 15*time.Second)
	t.Logf("reverse port answered again %s after the kill", took.Round(10*time.Millisecond))
	g = w.ok("", "get", "--key", key)
	sup, _ = g["supervisor"].(map[string]any)
	if sup["connected"] != true || sup["reconnects"].(float64) < 1 || sup["last_disconnect"] == nil {
		t.Errorf("supervisor after the kill = %v, want connected with reconnects >= 1", sup)
	}

	w.ok("", "stop", "--key", key)
	if g := w.ok("", "get", "--key", key); g["supervisor"].(map[string]any)["connected"] != false {
		t.Errorf("supervisor after stop = %v", g["supervisor"])
	}
	w.ok("", "start", "--key", key)
	took = awaitCurl(t, w, key, 15*time.Second)
	t.Logf("reverse port answered %s after start returned", took.Round(10*time.Millisecond))

	w.ok("", "delete", "--key", key)
}

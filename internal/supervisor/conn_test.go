package supervisor

import (
	"errors"
	"io"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kenkeiter/plasticturtle/internal/headless"
	"github.com/kenkeiter/plasticturtle/internal/ptcfg"
	"github.com/kenkeiter/plasticturtle/internal/state"
)

// The in-process ssh server is the "guest", so a reverse forward's guest port
// is a loopback port in this process, and the host service is an echo
// listener beside it.

func freeLoopbackPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

func hostEcho(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); _, _ = io.Copy(c, c) }()
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port
}

// echoes reports whether a connection to guest port vmPort reaches the echo.
func echoes(vmPort int) error {
	c, err := net.DialTimeout("tcp", "127.0.0.1:"+strconv.Itoa(vmPort), time.Second)
	if err != nil {
		return err
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(c, "ping"); err != nil {
		return err
	}
	_ = c.(*net.TCPConn).CloseWrite()
	b, err := io.ReadAll(c)
	if err != nil {
		return err
	}
	if string(b) != "ping" {
		return errors.New("echo returned " + strconv.Quote(string(b)))
	}
	return nil
}

// heldReverse is a held harness with one reverse forward to a host echo.
func heldReverse(t *testing.T) (*harness, int) {
	t.Helper()
	h := newHeldHarness(t, false)
	h.guestShutdown(0)
	vmPort := freeLoopbackPort(t)
	h.params.Held.ReversePorts = []headless.ReversePort{{VMPort: vmPort, HostPort: hostEcho(t)}}
	return h, vmPort
}

func (h *harness) conn() state.SupervisorConn {
	h.t.Helper()
	if inst := h.instanceRecord(); inst != nil && inst.Conn != nil {
		return *inst.Conn
	}
	return state.SupervisorConn{}
}

func TestHeldReverseForwardRedialsAfterTheConnectionDrops(t *testing.T) {
	h, vmPort := heldReverse(t)
	h.start()
	h.heldRunning()

	if err := echoes(vmPort); err != nil {
		t.Fatalf("guest port does not reach the host service: %v", err)
	}
	if c := h.conn(); !c.Connected || c.Reconnects != 0 || c.LastDisconnect != nil {
		t.Errorf("connection after boot = %+v, want connected, no reconnects", c)
	}

	h.srv.DropConnections() // the guest's sshd-session was killed
	eventually(t, "a reconnect", func() bool { return h.conn().Reconnects == 1 })
	if c := h.conn(); !c.Connected || c.LastDisconnect == nil {
		t.Errorf("connection after the redial = %+v, want connected with a last disconnect", c)
	}
	if err := echoes(vmPort); err != nil {
		t.Fatalf("guest port after the redial: %v", err)
	}
	if got := h.log.withPrefix("ssh connection lost: the connection closed"); len(got) != 1 {
		t.Errorf("lost-connection log lines = %q", got)
	}

	h.cancel()
	if err := h.finish(); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if c := h.conn(); c.Connected || c.Reconnects != 1 {
		t.Errorf("connection after stop = %+v, want disconnected, the count kept", c)
	}
}

func TestHeldKeepaliveMissesForceARedial(t *testing.T) {
	h, vmPort := heldReverse(t)
	h.start()
	h.heldRunning()
	h.clk.BlockUntil(heldRunningWaiters + 1) // the keepalive ticker

	// Answered keepalives change nothing.
	for range 3 {
		h.clk.Advance(ptcfg.KeepaliveInterval)
		time.Sleep(5 * time.Millisecond)
	}
	if c := h.conn(); c.Reconnects != 0 || !c.Connected {
		t.Fatalf("connection after answered keepalives = %+v", c)
	}

	// A guest that stops answering is dropped after two misses and redialed.
	h.srv.SetIgnoreKeepalives(true)
	for i := 0; len(h.log.withPrefix("ssh connection lost")) == 0; i++ {
		if i == 50 {
			t.Fatalf("no redial after unanswered keepalives; log:\n%s", strings.Join(h.log.all(), "\n"))
		}
		h.clk.Advance(ptcfg.KeepaliveInterval)
		time.Sleep(5 * time.Millisecond)
	}
	h.srv.SetIgnoreKeepalives(false)
	// The redial can beat the old connection's guest listener going away, in
	// which case the forward is refused and the redial backs off and retries.
	for i := 0; h.conn().Reconnects != 1; i++ {
		if i == 200 {
			t.Fatalf("no reconnect; log:\n%s", strings.Join(h.log.all(), "\n"))
		}
		h.clk.Advance(ptcfg.SSHRetryMax)
		time.Sleep(5 * time.Millisecond)
	}
	if got := h.log.withPrefix("keepalive unanswered"); len(got) != ptcfg.KeepaliveMisses {
		t.Errorf("miss log lines = %q, want %d", got, ptcfg.KeepaliveMisses)
	}
	if err := echoes(vmPort); err != nil {
		t.Fatalf("guest port after the redial: %v", err)
	}

	h.cancel()
	if err := h.finish(); err != nil {
		t.Fatalf("Run: %v", err)
	}
}

func TestHeldRefusedReverseForwardFailsTheBoot(t *testing.T) {
	h := newHeldHarness(t, false)
	h.guestShutdown(0)
	taken, err := net.Listen("tcp", "127.0.0.1:0") // the guest port is in use
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	h.params.Held.ReversePorts = []headless.ReversePort{{VMPort: taken.Addr().(*net.TCPAddr).Port, HostPort: 1}}
	h.start()
	h.holdSteady(settleSteps)

	if err := h.finish(); err == nil {
		t.Fatal("Run returned nil after a refused reverse forward")
	}
	inst := h.instanceRecord()
	if inst == nil || inst.Failure == nil || inst.Failure.Code != string(headless.CodeReversePortUnavailable) {
		t.Fatalf("record = %+v, want a reverse_port_unavailable failure", inst)
	}
	if got := h.fake.Existing(); len(got) != 1 {
		t.Errorf("vms = %v, want the failed create's clone deleted", got)
	}
}

func TestHeldParamsCheckReversePorts(t *testing.T) {
	h := newHeldHarness(t, false)
	for _, rp := range []headless.ReversePort{{VMPort: 22, HostPort: 80}, {VMPort: 2000, HostPort: 0}} {
		h.params.Held.ReversePorts = []headless.ReversePort{rp}
		if err := h.params.validate(); err == nil {
			t.Errorf("reverse port %+v accepted", rp)
		}
	}
}

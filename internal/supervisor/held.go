package supervisor

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"

	"github.com/kenkeiter/plasticturtle/internal/headless"
	"github.com/kenkeiter/plasticturtle/internal/ptcfg"
	"github.com/kenkeiter/plasticturtle/internal/sshx"
	"github.com/kenkeiter/plasticturtle/internal/state"
	"github.com/kenkeiter/plasticturtle/internal/tart"
)

// The held lifecycle: a clone the caller owns by key. It shares the boot path
// with the interactive lifecycle and parts company at teardown, where nothing
// is deleted unless the boot of a fresh clone failed, and the guest is asked to
// shut itself down rather than having its power cut.

// guestShutdownCommand is the graceful stop. `tart stop` without --timeout 0
// is itself a power-off on tart 2.41.1, so the guest has to be asked directly.
const guestShutdownCommand = "sudo -n shutdown -h now"

// What tart run prints on stderr for the two boot failures a caller can act
// on. tart exits 1 for both and for much else, so the text is the only signal.
const (
	stderrVMLimit       = "exceeds the system limit"               // a third macOS guest
	stderrSoftnetFailed = "Softnet process terminated prematurely" // the firewall shim exited
)

// runStderrTail bounds how much of tart run's stderr is kept for
// classification. The strings above arrive within the first lines.
const runStderrTail = 16 << 10

// codedError attaches a contract code to a boot failure without changing its
// text, which is what the interactive lifecycle logs and reports.
type codedError struct {
	code headless.Code
	err  error
}

func (e *codedError) Error() string { return e.err.Error() }
func (e *codedError) Unwrap() error { return e.err }

func coded(code headless.Code, err error) error { return &codedError{code: code, err: err} }

// tailBuffer keeps the last max bytes written to it.
type tailBuffer struct {
	mu  sync.Mutex
	max int
	b   []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.b = append(t.b, p...)
	if over := len(t.b) - t.max; over > 0 {
		t.b = append([]byte(nil), t.b[over:]...)
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.b)
}

// runStderrSink is where tart run's stderr goes: unchanged (inherited, which
// is supervisor.log) for an interactive instance, and teed into runStderr as
// well for a held one so its failure can be classified.
func (r *run) runStderrSink() io.Writer {
	if !r.held() {
		return nil
	}
	return io.MultiWriter(os.Stderr, r.runStderr)
}

// classify turns why a held instance stopped into the failure its record
// carries. fallback is the code when nothing more specific is known.
func (r *run) classify(err error, fallback headless.Code) *state.Failure {
	msg := r.stopReason
	if err != nil {
		msg = err.Error()
	}
	code := fallback
	stderr := r.runStderr.String()
	var ce *codedError
	switch {
	case strings.Contains(stderr, stderrVMLimit):
		code = headless.CodeVMLimit
	case strings.Contains(stderr, stderrSoftnetFailed):
		code = headless.CodeFirewallRefused
	case errors.As(err, &ce):
		code = ce.code
	}
	return &state.Failure{Code: string(code), Message: msg}
}

// heldTeardown stops a held instance and records it stopped, keeping its state
// directory and — unless this was a create that never came up — its clone.
func (r *run) heldTeardown(parent context.Context) {
	r.logf("teardown: %s", r.stopReason)
	ctx := context.WithoutCancel(parent)

	if r.published {
		if err := r.setState(state.StateStopping); err != nil {
			r.logf("marking stopping: %v", err)
		}
	}

	graceful := true
	if r.booted {
		graceful = r.heldStop(ctx)
	}
	if r.sshc != nil {
		if err := r.sshc.Close(); err != nil {
			r.logf("closing ssh connection: %v", err)
		}
	}

	var failure *state.Failure
	switch {
	case !r.published:
		failure = r.classify(r.bootErr, headless.CodeBootFailed)
	case r.stopKind == stopVMDied:
		failure = r.classify(nil, headless.CodeTartFailed)
	}
	if failure != nil {
		r.logf("failure: %s: %s", failure.Code, failure.Message)
	}

	// A create that never came up leaves nothing the caller asked to keep. The
	// waiting `vm create` removes the record once it has read the failure.
	if !r.published && !r.p.Held.Start {
		r.deleteClone(ctx)
	}

	err := r.withInstance(func(inst *state.Instance) error {
		inst.State = state.StateStopped
		inst.VMIP, inst.VMPID = "", 0
		inst.Failure = failure
		inst.Graceful = graceful
		if inst.Conn != nil {
			inst.Conn.Connected = false
		}
		return nil
	})
	if err != nil {
		r.logf("marking stopped: %v", err)
	}

	if r.killVM != nil {
		r.killVM()
	}
}

// heldStop shuts the guest down, falling back to tart's power-off, and
// reports whether the guest went by itself.
func (r *run) heldStop(ctx context.Context) bool {
	select {
	case <-r.childDone:
		return true // already gone; nothing was powered off
	default:
	}

	if r.shutdownGuest(ctx) {
		select {
		case <-r.childDone:
			r.logf("guest shut down")
			return true
		case <-r.clk.After(ptcfg.GracefulStopTimeout):
			r.logf("guest did not shut down within %s", ptcfg.GracefulStopTimeout)
		}
	}

	if err := r.d.Tart.Stop(ctx, r.vmName(), true); err != nil && !errors.Is(err, tart.ErrNotRunning) {
		r.logf("forced stop: %v", err)
	}
	select {
	case <-r.childDone:
		r.logf("vm powered off")
	case <-r.clk.After(ptcfg.GracefulStopTimeout):
		r.logf("vm still running after forced stop")
	}
	return false
}

// shutdownGuest asks the guest to halt and reports whether that request may
// be in flight. A connection that drops mid-command is the expected outcome of
// a shutdown and counts; a refusal (sudo wanting a password) or a connection
// that cannot run anything at all does not, and goes straight to the power-off.
func (r *run) shutdownGuest(ctx context.Context) bool {
	try := func(cl *sshx.Client) (sent bool, noSession bool) {
		cctx, cancel := context.WithTimeout(ctx, ptcfg.GuestProbeTimeout)
		defer cancel()
		status, err := cl.RunCommand(cctx, guestShutdownCommand)
		switch {
		case errors.Is(err, sshx.ErrNoSession):
			return false, true
		case err != nil:
			r.logf("guest shutdown: %v (expected while the guest halts)", err)
			return true, false
		case status != 0:
			r.logf("guest shutdown refused: %q exited %d", guestShutdownCommand, status)
			return false, false
		}
		return true, false
	}

	if r.sshc != nil {
		sent, dead := try(r.sshc)
		if !dead {
			return sent
		}
	}
	// The supervisor's own connection is gone (a guest that slept, say). One
	// fresh dial decides whether the guest can still be asked at all.
	dctx, cancel := context.WithTimeout(ctx, ptcfg.GuestProbeTimeout)
	defer cancel()
	cl, err := sshx.Dial(dctx, net.JoinHostPort(r.vmIP, strconv.Itoa(sshPort)), r.d.Creds)
	if err != nil {
		r.logf("guest shutdown: %v", err)
		return false
	}
	defer func() { _ = cl.Close() }()
	sent, _ := try(cl)
	return sent
}

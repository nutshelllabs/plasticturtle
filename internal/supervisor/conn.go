package supervisor

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"time"

	"github.com/kenkeiter/plasticturtle/internal/headless"
	"github.com/kenkeiter/plasticturtle/internal/ptcfg"
	"github.com/kenkeiter/plasticturtle/internal/sshx"
	"github.com/kenkeiter/plasticturtle/internal/state"
)

// A held supervisor's ssh connection carries the instance's reverse forwards,
// so unlike an interactive one it does not merely report a drop: it notices
// one (a keepalive, or the connection ending), redials while the VM lives, and
// asks for every forward again. A host sleep is the case this exists for: the
// guest and tart survive it, a TCP connection may not.

// openReverse requests every reverse forward on cl. A refusal is
// reverse_port_unavailable.
func (r *run) openReverse(cl *sshx.Client) error {
	if !r.held() {
		return nil
	}
	for _, rp := range r.p.Held.ReversePorts {
		if _, err := cl.Reverse(rp.VMPort, rp.HostPort, r.d.Logf); err != nil {
			if errors.Is(err, sshx.ErrReverseRefused) {
				return coded(headless.CodeReversePortUnavailable, err)
			}
			return err
		}
		r.logf("reverse forward: guest 127.0.0.1:%d -> host 127.0.0.1:%d", rp.VMPort, rp.HostPort)
	}
	return nil
}

// maintainConn is the held instance's connection watcher. It owns r.sshc from
// publish until it returns, which it does once a stop is requested; teardown
// reads r.sshc only after that.
func (r *run) maintainConn() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-r.stopped:
			cancel()
		case <-ctx.Done():
		}
	}()

	for {
		why := r.watchConn(ctx, r.sshc)
		if ctx.Err() != nil {
			return
		}
		r.logf("ssh connection lost: %s; reconnecting", why)
		_ = r.sshc.Close()
		r.sshc = nil
		r.noteConn(false)

		cl := r.reconnect(ctx)
		if cl == nil {
			return
		}
		r.sshc = cl
		r.noteConn(true)
	}
}

// watchConn returns why cl is no longer usable, or "" once ctx is done.
//
// Global requests are answered in order, so a second keepalive behind an
// unanswered one could not be answered either: while one is outstanding, each
// tick only counts it as a miss once it is GuestProbeTimeout old.
func (r *run) watchConn(ctx context.Context, cl *sshx.Client) string {
	tk := r.clk.NewTicker(ptcfg.KeepaliveInterval)
	defer tk.Stop()
	var (
		pending chan error
		sentAt  time.Time
		misses  int
	)
	for {
		select {
		case <-ctx.Done():
			return ""
		case <-cl.Done():
			return "the connection closed"
		case err := <-pending:
			pending = nil
			if err != nil {
				return fmt.Sprintf("keepalive failed: %v", err)
			}
			misses = 0
		case <-tk.C():
			if pending == nil {
				pending, sentAt = make(chan error, 1), r.clk.Now()
				go func(p chan<- error) { p <- cl.Keepalive() }(pending)
				continue
			}
			if r.clk.Now().Sub(sentAt) < ptcfg.GuestProbeTimeout {
				continue
			}
			misses++
			r.logf("keepalive unanswered (%d of %d)", misses, ptcfg.KeepaliveMisses)
			if misses >= ptcfg.KeepaliveMisses {
				return fmt.Sprintf("%d keepalives unanswered", misses)
			}
		}
	}
}

// reconnect dials the guest until it has a connection with every reverse
// forward in place, backing off between ptcfg.SSHRetryInitial and
// ptcfg.SSHRetryMax and never giving up while the VM lives (a stop is what
// ends it). A failed dial re-reads the guest's address, which a sleep can
// change.
func (r *run) reconnect(ctx context.Context) *sshx.Client {
	backoff := ptcfg.SSHRetryInitial
	for attempt := 1; ; attempt++ {
		cl, err := r.dialGuest(ctx)
		if err == nil {
			if err = r.openReverse(cl); err == nil {
				r.logf("reconnected to %s (attempt %d)", r.vmIP, attempt)
				return cl
			}
			// Most likely the old connection's sshd-session still holds the
			// guest port; it goes once the guest notices that connection is
			// dead.
			_ = cl.Close()
		} else if ip, ierr := r.d.Tart.IP(ctx, r.vmName()); ierr == nil && ip != "" && ip != r.vmIP {
			r.logf("guest address is now %s (was %s)", ip, r.vmIP)
			r.vmIP = ip
		}
		if ctx.Err() != nil {
			return nil
		}
		r.logf("reconnect attempt %d: %v", attempt, err)
		select {
		case <-r.clk.After(backoff):
		case <-ctx.Done():
			return nil
		}
		if backoff *= 2; backoff > ptcfg.SSHRetryMax {
			backoff = ptcfg.SSHRetryMax
		}
	}
}

// dialGuest makes one dial, bounded by ptcfg.GuestProbeTimeout so that a guest
// that accepts TCP but never finishes a handshake costs one attempt, not the
// watcher.
func (r *run) dialGuest(ctx context.Context) (*sshx.Client, error) {
	dctx, cancel := context.WithTimeout(ctx, ptcfg.GuestProbeTimeout)
	defer cancel()
	return sshx.Dial(dctx, net.JoinHostPort(r.vmIP, strconv.Itoa(sshPort)), r.d.Creds)
}

// noteConn records a disconnect or a reconnect for `vm get`.
func (r *run) noteConn(connected bool) {
	now := r.clk.Now()
	err := r.withInstance(func(inst *state.Instance) error {
		if inst.Conn == nil {
			inst.Conn = &state.SupervisorConn{}
		}
		inst.Conn.Connected = connected
		if connected {
			inst.Conn.Reconnects++
		} else {
			inst.Conn.LastDisconnect = &now
		}
		if inst.State == state.StateRunning {
			inst.VMIP = r.vmIP
		}
		return nil
	})
	if err != nil {
		r.logf("recording connection state: %v", err)
	}
}

package supervisor

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"time"

	"github.com/kenkeiter/plasticturtle/internal/config"
	"github.com/kenkeiter/plasticturtle/internal/headless"
	"github.com/kenkeiter/plasticturtle/internal/progname"
	"github.com/kenkeiter/plasticturtle/internal/ptcfg"
	"github.com/kenkeiter/plasticturtle/internal/sshx"
	"github.com/kenkeiter/plasticturtle/internal/sys"
	"github.com/kenkeiter/plasticturtle/internal/tart"
)

// errBootTimeout is what every step of the boot reports once the overall
// deadline has passed, so the log names the timeout rather than whichever
// syscall happened to be cancelled by it.
var errBootTimeout = fmt.Errorf("did not become reachable within %s", ptcfg.BootTimeout)

// boot clones, configures, starts and connects to the guest.
//
// ptcfg.BootTimeout bounds the whole sequence rather than any single step: a
// clone that takes 90 seconds and an sshd that takes 90 more is a failed boot
// even though neither step was individually slow, and that is the only bound a
// user waiting at a spinner can reason about.
func (r *run) boot(ctx, vmCtx context.Context) error {
	// A held instance has no project file and so nothing a user allowed: its
	// caller handed the config over directly, which is the whole point.
	if !r.held() {
		if err := r.checkTrust(); err != nil {
			return err
		}
	}
	if err := r.checkMounts(); err != nil {
		return err
	}

	bootCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	expired := make(chan struct{})
	defer close(expired)
	go func() {
		select {
		case <-r.clk.After(ptcfg.BootTimeout):
			cancel()
		case <-r.stopped:
			// A SIGTERM during a two-minute boot must not wait out the boot.
			// Cancelling here is what aborts a dial or a probe already in
			// flight; the loops below notice on their own.
			cancel()
		case <-expired:
		}
	}()

	name := r.vmName()
	if r.p.Persist {
		// Nothing is created and nothing will be destroyed: this boots the
		// user's own image, and every write the guest makes lands in it. The
		// shell has already confirmed the image exists locally and is not
		// running elsewhere; those are questions with a terminal to answer on.
		r.logf("persist: booting %s in place; changes are kept", name)
	} else if r.held() && r.p.Held.Start {
		r.logf("held: starting existing clone %s", name)
	} else {
		if err := r.d.Tart.Clone(bootCtx, r.p.Config.Image, name); err != nil {
			code := headless.CodeTartFailed
			if errors.Is(err, tart.ErrNotFound) {
				code = headless.CodeImageNotFound
			}
			return coded(code, fmt.Errorf("clone %s: %w", r.p.Config.Image, err))
		}
		// From here on there is a clone on disk, so every failure path below
		// has to go through teardown rather than simply returning.
		r.cloned = true
		r.logf("cloned %s from %s", name, r.p.Config.Image)
	}

	if r.p.Config.CPU != 0 || r.p.Config.Memory != 0 {
		// Under --persist this edits the image's own settings, which outlast
		// the session exactly as its disk does. That is the flag's bargain, and
		// the config is the only statement anyone has made about what this VM
		// should be given.
		if err := r.d.Tart.Set(bootCtx, name, r.p.Config.CPU, r.p.Config.Memory); err != nil {
			return coded(headless.CodeTartFailed, fmt.Errorf("set resources: %w", err))
		}
		r.logf("resources: cpu=%d memory=%d MiB (zero means inherit)", r.p.Config.CPU, r.p.Config.Memory)
	}

	softnet, netEnv, err := r.networkRunOpts()
	if err != nil {
		return err
	}
	proc, err := r.d.Tart.Run(vmCtx, name, tart.RunOpts{
		// Item 12 of the implementation plan: honored, not forced by the
		// wrapper. Omitting it opens a UI window for every VM pt boots.
		NoGraphics: true,
		Dirs:       dirShares(r.p.Config.Mounts),
		Softnet:    softnet,
		Env:        netEnv,
		Stderr:     r.runStderrSink(),
	})
	if err != nil {
		return coded(headless.CodeTartFailed, fmt.Errorf("run %s: %w", name, err))
	}
	r.booted = true
	r.vmPID = proc.Pid()
	r.watchChild(proc)
	r.logf("started vm %s (pid %d)", name, proc.Pid())

	ip, err := r.waitForIP(bootCtx)
	if err != nil {
		return err
	}
	r.vmIP = ip
	r.logf("guest address is %s", ip)

	if err := r.checkVMNetCollision(); err != nil {
		return err
	}

	addr, err := r.waitForSSHD(bootCtx)
	if err != nil {
		return err
	}

	cl, err := sshx.DialWithRetry(bootCtx, addr, r.d.Creds, r.clk)
	if err != nil {
		// A dial that ran out of time reports a cancelled context, which says
		// nothing. Lead with why the waiting stopped and keep the guest's last
		// answer, which is the part that names a wrong password or a refused
		// connection.
		if ierr := r.bootInterrupted(bootCtx); ierr != nil {
			return fmt.Errorf("%w (last ssh error: %v)", ierr, err)
		}
		return fmt.Errorf("connect to guest: %w", err)
	}
	r.sshc = cl

	if r.held() {
		if err := r.waitGuestReady(bootCtx, addr); err != nil {
			return err
		}
		if err := r.openReverse(cl); err != nil {
			return err
		}
	}

	return r.openTunnels(ctx)
}

// waitGuestReady holds a held boot in creating until the guest passes the
// check `vm get` reports as ready, a fresh dial and a command that runs, and
// keeps passing it for ptcfg.GuestReadySettle.
//
// The supervisor's own connection is not that evidence, and neither is one
// passing probe. Every boot of a real guest has one guest-wide stall, while its
// GUI login comes up, in which new handshakes take longer than the probe bound.
// On a kept clone's second boot it came before the first pass; on a first boot
// it came up to ~8 s after it, so a caller told ready by `vm create` could not
// reach the guest. Once a probe passes it is repeated every
// ptcfg.GuestReadyInterval; a failure restarts the window from the next pass
// and returns to the ssh backoff. Each attempt is bounded by
// ptcfg.GuestProbeTimeout, and the whole wait by the boot context.
func (r *run) waitGuestReady(ctx context.Context, addr string) error {
	backoff := ptcfg.SSHRetryInitial
	var steadySince time.Time // zero while the guest is not passing
	for {
		if err := r.bootInterrupted(ctx); err != nil {
			return err
		}
		err := sshx.ProbeGuest(ctx, addr, r.d.Creds)
		wait := ptcfg.GuestReadyInterval
		switch {
		case err == nil && steadySince.IsZero():
			steadySince = r.clk.Now()
			r.logf("guest answered; waiting %s for it to hold steady", ptcfg.GuestReadySettle)
		case err == nil:
			if r.clk.Now().Sub(steadySince) >= ptcfg.GuestReadySettle {
				r.logf("guest is ready: fresh connections ran a command for %s", ptcfg.GuestReadySettle)
				return nil
			}
		default:
			if !steadySince.IsZero() {
				r.logf("guest readiness lapsed after %s: %v", r.clk.Now().Sub(steadySince).Round(100*time.Millisecond), err)
				steadySince, backoff = time.Time{}, ptcfg.SSHRetryInitial
			} else {
				r.logf("guest not ready yet: %v", err)
			}
			wait = backoff
			if backoff *= 2; backoff > ptcfg.SSHRetryMax {
				backoff = ptcfg.SSHRetryMax
			}
		}
		if serr := r.sleep(ctx, wait); serr != nil {
			if err != nil {
				return fmt.Errorf("%w (last readiness probe: %v)", serr, err)
			}
			return serr
		}
	}
}

// watchChild turns the tart run child's exit into a teardown request.
//
// The goroutine is the third watcher: it cannot select on r.stopped because
// Process.Wait does not take a context, so instead it closes childDone, which
// boot and teardown both wait on. A stop that was already requested wins,
// leaving this exit correctly recorded as a consequence rather than a cause.
func (r *run) watchChild(proc sys.Process) {
	go func() {
		err := proc.Wait()
		r.childErr = err
		close(r.childDone)
		if err != nil {
			r.requestStop(stopVMDied, "tart run exited: %v", err)
			return
		}
		r.requestStop(stopVMDied, "tart run exited")
	}()
}

// waitForIP polls tart ip until the guest has a DHCP lease.
func (r *run) waitForIP(ctx context.Context) (string, error) {
	for {
		if err := r.bootInterrupted(ctx); err != nil {
			return "", err
		}
		ip, err := r.d.Tart.IP(ctx, r.vmName())
		if err == nil && ip != "" {
			return ip, nil
		}
		if err != nil && !errors.Is(err, tart.ErrNoIP) {
			// ErrNoIP is the expected answer for most of a boot. Anything else
			// is worth a line in the log, but not worth abandoning the boot
			// over: a single failed tart invocation is not a failed VM.
			r.logf("waiting for address: %v", err)
		}
		if err := r.sleep(ctx, ptcfg.IPPollInterval); err != nil {
			return "", err
		}
	}
}

// waitForSSHD probes the guest's ssh port until something accepts.
//
// The probe exists so the log distinguishes "the guest is not listening yet"
// from "the guest refused our credentials"; the dial that follows would retry
// on its own, but its failures all look alike.
//
// The address is re-resolved between probes. A clone that keeps its image's
// MAC address inherits that MAC's DHCP leases, and tart ip can report a stale
// one from an earlier boot on another subnet before the guest's own lease
// lands; probing only the first answer would wait out the boot timeout on an
// address nobody holds.
func (r *run) waitForSSHD(ctx context.Context) (string, error) {
	backoff := ptcfg.SSHRetryInitial
	for {
		if err := r.bootInterrupted(ctx); err != nil {
			return "", err
		}
		addr := net.JoinHostPort(r.vmIP, strconv.Itoa(sshPort))
		if err := sshx.ProbeTCP(ctx, addr); err == nil {
			r.logf("sshd is accepting connections on %s", addr)
			return addr, nil
		}
		if ip, err := r.d.Tart.IP(ctx, r.vmName()); err == nil && ip != "" && ip != r.vmIP {
			r.logf("guest address is now %s (was %s)", ip, r.vmIP)
			r.vmIP = ip
		}
		if err := r.sleep(ctx, backoff); err != nil {
			return "", err
		}
		if backoff *= 2; backoff > ptcfg.SSHRetryMax {
			backoff = ptcfg.SSHRetryMax
		}
	}
}

// bootInterrupted reports the one-line reason the boot cannot continue.
//
// The reasons are ordered by how much they explain: a dead child says why the
// context was cancelled, and a requested stop says why nothing was waited for.
// Reporting the bare cancellation instead would tell a user reading
// supervisor.log only that something gave up.
func (r *run) bootInterrupted(ctx context.Context) error {
	select {
	case <-r.childDone:
		if r.childErr != nil {
			return fmt.Errorf("vm exited during boot: %w", r.childErr)
		}
		return errors.New("vm exited during boot")
	default:
	}
	select {
	case <-r.stopped:
		return fmt.Errorf("boot abandoned: %s", r.stopReason)
	default:
	}
	if ctx.Err() != nil {
		return errBootTimeout
	}
	return nil
}

// sleep waits d, or returns early with the reason the boot is over. It goes
// through the injected clock so that a 120-second boot timeout is testable in
// microseconds.
func (r *run) sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-r.clk.After(d):
		return nil
	case <-r.childDone:
		return r.bootInterrupted(ctx)
	case <-r.stopped:
		return r.bootInterrupted(ctx)
	case <-ctx.Done():
		return r.bootInterrupted(ctx)
	}
}

// openTunnels establishes every forward the shell negotiated.
//
// A forward that cannot be established fails the boot. The alternative —
// running without it — would leave instance.json advertising a port that
// nothing is listening on, so plasticturtle ports would report a forward that silently
// is not there.
func (r *run) openTunnels(ctx context.Context) error {
	for _, f := range r.p.Ports {
		hostAddr := net.JoinHostPort("127.0.0.1", strconv.Itoa(f.HostPort))
		remote := guestAddrs(r.vmIP, f.VMPort)

		_, err := r.sshc.ForwardAny(ctx, hostAddr, remote, r.d.Logf)
		if err != nil {
			// plasticturtle shell released its probe listener microseconds before spawning
			// us, so a bind failure here is most likely somebody else winning
			// that gap. One retry costs a quarter second and covers it.
			r.logf("forward %s: %v; retrying once", hostAddr, err)
			if serr := r.sleep(ctx, ptcfg.SSHRetryInitial); serr != nil {
				return serr
			}
			if _, err = r.sshc.ForwardAny(ctx, hostAddr, remote, r.d.Logf); err != nil {
				return fmt.Errorf("forward host port %d: %w", f.HostPort, err)
			}
		}
		r.logf("forwarding 127.0.0.1:%d -> %s in guest", f.HostPort, remote)
	}
	return nil
}

// guestAddrs lists the addresses inside the guest a forward may dial, in
// preference order.
//
// Loopback first: most services bind only there, and it is the address the
// guest itself would use. The guest's external address follows as a fallback
// for a service bound only to its LAN interface.
//
// This deliberately does not probe. The previous implementation probed the
// external address from the HOST at tunnel-setup time and picked a winner --
// which asked the wrong machine (the dial happens inside the guest) at the
// wrong moment (nothing is listening on either candidate seconds after boot),
// so it answered "no" every time and hardcoded loopback. The choice belongs to
// the first real connection; see Client.ForwardAny.
func guestAddrs(vmIP string, vmPort int) []string {
	loopback := net.JoinHostPort("127.0.0.1", strconv.Itoa(vmPort))
	ip := net.ParseIP(vmIP)
	if vmIP == "" || ip == nil || ip.IsLoopback() {
		return []string{loopback}
	}
	return []string{loopback, net.JoinHostPort(vmIP, strconv.Itoa(vmPort))}
}

// checkMounts re-verifies every share's host path.
//
// plasticturtle shell checked these already and reported them on a terminal, which is the
// error message that matters. This second check is defense in depth: the
// supervisor is what hands the paths to tart, and a directory that disappeared
// between the two would otherwise become a confusing tart failure.
// checkTrust refuses to boot a config the user never approved.
//
// plasticturtle shell already made this check, and anyone who can invoke `plasticturtle _supervise`
// can invoke `tart` directly — so this grants no new capability and is not a
// security boundary. It is here so that the trust decision is layered rather
// than made in exactly one place: _supervise takes a full config (image,
// mounts, modes) on stdin and acts on it, and "the only caller is well-behaved"
// is the kind of assumption that stops being true quietly.
//
// It checks the snapshotted hash against the trust database rather than
// re-hashing the file on disk. The config is deliberately snapshotted at
// creation (spec §6.2), and the file may legitimately have changed or been
// deleted since — re-reading it would refuse boots the design explicitly
// allows.
//
// One benign race remains: re-allowing an edited config in the moment between
// plasticturtle shell's check and this one leaves the old hash no longer in the database,
// and this boot is refused. The next plasticturtle shell succeeds.
func (r *run) checkTrust() error {
	if r.d.Trust == nil {
		return errors.New("supervisor: no trust database")
	}
	path := r.p.Config.ProjectPath
	allowed, err := r.d.Trust.Check(path, r.p.ConfigHash)
	if err != nil {
		return fmt.Errorf("supervisor: check trust for %s: %w", path, err)
	}
	if !allowed {
		return fmt.Errorf("supervisor: refusing to boot %s: its config is not allowed (%s); run: %s allow", path, r.p.ConfigHash, progname.Get())
	}
	return nil
}

func (r *run) checkMounts() error {
	var errs []error
	for _, m := range r.p.Config.Mounts {
		st, err := os.Stat(m.HostPath)
		switch {
		case errors.Is(err, os.ErrNotExist):
			errs = append(errs, fmt.Errorf("mount %q: host path %s does not exist", m.Name, m.HostPath))
		case err != nil:
			errs = append(errs, fmt.Errorf("mount %q: host path %s: %w", m.Name, m.HostPath, err))
		case !st.IsDir():
			errs = append(errs, fmt.Errorf("mount %q: host path %s is not a directory", m.Name, m.HostPath))
		}
	}
	return errors.Join(errs...)
}

// dirShares renders the resolved mounts as tart --dir arguments.
func dirShares(mounts []config.ResolvedMount) []tart.DirShare {
	out := make([]tart.DirShare, 0, len(mounts))
	for _, m := range mounts {
		out = append(out, tart.DirShare{
			Name:     m.Name,
			HostPath: m.HostPath,
			ReadOnly: m.Mode == config.ModeRO,
		})
	}
	return out
}

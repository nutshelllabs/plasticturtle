// Package ptcfg holds the tunable constants shared across Plastic Turtle.
//
// Every timeout, poll interval and debounce named in the design document lives
// here. No other package may hard-code a duration: a literal in the middle of
// the supervisor's watch loop is a timing bug waiting to be discovered by a
// user, not by a test.
package ptcfg

import "time"

// Boot path.
const (
	// BootTimeout bounds the whole clone -> run -> SSH-reachable sequence.
	BootTimeout = 120 * time.Second

	// SSHRetryInitial and SSHRetryMax bound the exponential backoff used while
	// waiting for sshd inside a freshly booted guest. Backoff applies only on
	// the boot path; an established session that drops is reported, not retried.
	SSHRetryInitial = 250 * time.Millisecond
	SSHRetryMax     = 2 * time.Second

	// IPPollInterval is how often `tart ip` is polled while the guest acquires
	// a DHCP lease.
	IPPollInterval = 500 * time.Millisecond

	// TCPProbeTimeout bounds a single dial attempt against the guest's :22.
	TCPProbeTimeout = 2 * time.Second

	// GuestReadySettle is how long a held boot's readiness probe must keep
	// passing, with no failure, before the boot publishes running.
	//
	// Every boot of macos-golden-gate-base (tart 2.41.1) has one guest-wide
	// stall, 5-10 s wide, in which new ssh handshakes take over 5 s: the
	// auto-login GUI session's CPU storm (load average 77 at 50 s uptime). On a
	// first boot it began up to ~8 s after the first passing probe, so a gate
	// that trusted one pass let `vm create` report ready into it. 15 s covers
	// that onset with margin (plasticturtle-cve.5).
	GuestReadySettle = 15 * time.Second

	// GuestReadyInterval is how often the readiness probe repeats during the
	// settle window: once a second, the resolution the stall was measured at.
	GuestReadyInterval = 1 * time.Second
)

// Supervisor loops.
const (
	// HeartbeatInterval is how often the supervisor touches its heartbeat file.
	HeartbeatInterval = 5 * time.Second

	// HeartbeatStaleAfter is the age past which readers treat a supervisor as
	// unhealthy even if its PID is still alive (three missed beats).
	HeartbeatStaleAfter = 15 * time.Second

	// SessionPollInterval is how often the supervisor rescans the session dir.
	SessionPollInterval = 2 * time.Second

	// SessionEmptyDebounce is how long the session set must stay empty before
	// teardown begins. It exists so that `exit && plasticturtle shell` re-entry does not
	// destroy the VM out from under the user.
	SessionEmptyDebounce = 3 * time.Second

	// GracefulStopTimeout bounds `tart stop` before escalating to --force.
	GracefulStopTimeout = 30 * time.Second

	// ReclaimTimeout bounds the whole force-stop-and-delete of a VM whose
	// supervisor died.
	//
	// It exists because that reclaim runs under the project's exclusive lock,
	// which makes it the longest lock hold in the system and the only one whose
	// duration pt does not control: without a bound, one wedged `tart delete`
	// blocks every other invocation for that project forever. Generous enough
	// for a real delete of a large clone (measured at a few seconds), short
	// enough that a stuck one resolves on its own.
	ReclaimTimeout = 60 * time.Second
)

// Attach path.
const (
	// CreatingPollInterval is how often a second `plasticturtle shell` re-reads
	// instance.json while waiting for state to reach running.
	CreatingPollInterval = 250 * time.Millisecond

	// StoppingWaitTimeout bounds waiting for a stopping instance to reach dead
	// before a re-entering `plasticturtle shell` creates a fresh one.
	StoppingWaitTimeout = 45 * time.Second

	// BannerRefreshInterval is how often the shell's status banner re-reads
	// the session count and samples the VM's CPU and memory. Every attached
	// shell runs this loop, so it must stay cheap: one shared-lock directory
	// read and one ps invocation per tick.
	BannerRefreshInterval = 2 * time.Second

	// GuestProbeTimeout bounds the small setup commands pt runs inside the
	// guest between "the VM is up" and "the user has a prompt" — currently the
	// terminfo negotiation that decides what TERM the session requests.
	//
	// Short on purpose: everything behind it is an improvement on a fallback
	// that already works, so a guest slow to answer costs the user a plainer
	// TERM, never a slower prompt.
	GuestProbeTimeout = 5 * time.Second

	// KeepaliveInterval is how often a held supervisor sends
	// keepalive@openssh.com on its own ssh connection. A keepalive still
	// unanswered GuestProbeTimeout after it was sent is a miss, counted at each
	// tick, and KeepaliveMisses in a row end the connection and start a redial.
	// That bounds noticing a silent guest to about 15 s; a connection the guest
	// closes is noticed at once.
	KeepaliveInterval = 5 * time.Second
	KeepaliveMisses   = 2

	// ExecDialTimeout bounds `vm exec`'s own dial and handshake, and its
	// workdir probe. Generous next to GuestProbeTimeout: a held guest that
	// passed its readiness gate answers in about a second, and a caller would
	// rather wait out a slow handshake than retry a guest_unreachable.
	ExecDialTimeout = 30 * time.Second
)

// Locking.
const (
	// LockTimeout bounds acquiring a project's flock. Hold times are meant to
	// be sub-millisecond; anything approaching this indicates a stuck process.
	LockTimeout = 10 * time.Second

	// LockRetryInterval is the flock polling interval.
	LockRetryInterval = 20 * time.Millisecond

	// StatusLockWait is how long a read-only status command waits for one
	// project's shared lock before skipping it.
	//
	// Deliberately a small multiple of the poll interval rather than
	// LockTimeout: a sweep across N wedged projects would otherwise cost
	// N x LockTimeout, and for a report a busy project is a skip, not a
	// failure. It lives here rather than in each caller so that plasticturtle list and
	// plasticturtle ports --global cannot drift apart.
	StatusLockWait = 5 * LockRetryInterval
)

// Shell plugin.
const (
	// CheckTrustBudget is the wall-clock budget for `plasticturtle _check-trust`. The zsh
	// chpwd hook runs it on every directory change, so exceeding this is a
	// user-visible regression. Enforced by a benchmark, not at runtime.
	CheckTrustBudget = 10 * time.Millisecond
)

// PortRemapOffset is the preferred offset applied when a configured host port
// is already bound: try hostPort+10000 first, then fall back to an ephemeral
// port from the kernel.
const PortRemapOffset = 10000

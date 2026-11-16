// Package supervisor implements plasticturtle _supervise, the detached process that owns
// one instance for its entire life.
//
// It is not a daemon. It is spawned by the plasticturtle shell that creates an instance,
// it owns exactly that instance's tart run child and SSH tunnels, and it exits
// when the last session leaves. Nothing else in the system outlives a VM.
//
// Its parameters arrive as JSON on stdin rather than argv: mount paths and
// ports would otherwise be visible in ps output to every user on the machine.
package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/kenkeiter/plasticturtle/internal/config"
	"github.com/kenkeiter/plasticturtle/internal/headless"
	"github.com/kenkeiter/plasticturtle/internal/ports"
	"github.com/kenkeiter/plasticturtle/internal/sshx"
	"github.com/kenkeiter/plasticturtle/internal/state"
	"github.com/kenkeiter/plasticturtle/internal/sys"
	"github.com/kenkeiter/plasticturtle/internal/tart"
	"github.com/kenkeiter/plasticturtle/internal/trust"
)

// Params is everything the supervisor needs, decoded from stdin.
//
// The config is snapshotted here at instance creation. Later edits to
// .plasticturtle — even re-allowed ones — apply only to the next instance,
// which is what makes a running VM's mounts and image immutable for its
// lifetime.
type Params struct {
	ProjectID    string           `json:"projectId"`
	InstanceName string           `json:"instanceName"`
	ConfigHash   string           `json:"configHash"`
	Config       *config.Resolved `json:"config"`
	Ports        []ports.Resolved `json:"ports"`
	StateRoot    string           `json:"stateRoot"`

	// Persist boots Config.Image itself rather than a clone of it, so that
	// everything the guest writes outlives the session. It changes exactly two
	// things about this supervisor's life — nothing is cloned on the way in,
	// and nothing is deleted on the way out — but it is the difference between
	// owning a VM and borrowing the user's.
	Persist bool `json:"persist,omitempty"`

	// Held, when set, makes this a held instance: a clone the caller owns by
	// key. There is no project, no trust check and no session watcher; a
	// SIGTERM stops the guest and keeps its disk, and nothing but `vm delete`
	// removes the clone. ConfigHash and Config.ProjectPath are then unused.
	Held *Held `json:"held,omitempty"`
}

// Held is the held-lifecycle part of Params.
type Held struct {
	// Key is the caller's key; ProjectID must be state.HeldProjectID(Key).
	Key string `json:"key"`

	// Start boots the clone InstanceName already names instead of cloning
	// Config.Image. A failed start keeps the clone; a failed create deletes it.
	Start bool `json:"start,omitempty"`

	// ReversePorts are requested on the supervisor's ssh connection once the
	// guest is ready, and again after every reconnect.
	ReversePorts []headless.ReversePort `json:"reversePorts,omitempty"`
}

// ParseParams decodes Params from r, validating that every required field is
// present.
func ParseParams(r io.Reader) (*Params, error) {
	if r == nil {
		return nil, errors.New("supervisor: no parameter stream")
	}
	dec := json.NewDecoder(r)
	// Strict: this is a private protocol between two runs of the same binary,
	// so an unknown key is a bug, and silently dropping (say) a misspelled
	// "ports" would boot a VM with no forwards and no complaint.
	dec.DisallowUnknownFields()

	var p Params
	if err := dec.Decode(&p); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, errors.New("supervisor: no parameters on stdin")
		}
		return nil, fmt.Errorf("supervisor: decode parameters: %w", err)
	}
	// One object, nothing after it. Trailing data means the writer and the
	// reader disagree about the protocol, which is worth failing on now rather
	// than acting on half a message.
	var extra json.RawMessage
	if err := dec.Decode(&extra); err == nil {
		return nil, errors.New("supervisor: trailing data after parameters")
	} else if !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("supervisor: decode parameters: %w", err)
	}

	if err := p.validate(); err != nil {
		return nil, err
	}
	return &p, nil
}

// EncodeParams writes p as JSON, for plasticturtle shell to pipe to the child.
func EncodeParams(w io.Writer, p *Params) error {
	if w == nil {
		return errors.New("supervisor: no parameter sink")
	}
	if p == nil {
		return errors.New("supervisor: nil parameters")
	}
	// Validated on the way out as well as on the way in: the spawning shell
	// gets a diagnosable error on its own terminal, whereas the supervisor's
	// complaint would land in a log file nobody is watching yet.
	if err := p.validate(); err != nil {
		return err
	}
	if err := json.NewEncoder(w).Encode(p); err != nil {
		return fmt.Errorf("supervisor: encode parameters: %w", err)
	}
	return nil
}

// Deps are the supervisor's injected collaborators. Tests supply a tart.Fake,
// a sys.FakeClock and a temp state root, which is what makes the full
// lifecycle — including the 3-second teardown debounce — assertable in
// microseconds.
type Deps struct {
	Tart  tart.Client
	Store *state.Store
	Clock sys.Clock
	Creds sshx.Credentials

	// Trust is consulted before anything is cloned. Nil means "open the one in
	// Store.Root", which is what the real _supervise does; tests inject their
	// own. See run.checkTrust for why the supervisor re-checks at all.
	Trust trust.Store

	// Logf writes to supervisor.log. It is the only channel the supervisor
	// has: it is detached, so anything it prints to a terminal goes nowhere.
	Logf func(format string, args ...any)
}

// Run executes the full instance lifecycle and returns when the instance is
// dead:
//
//  1. clone the image, apply resource overrides, boot with the configured
//     directory shares;
//  2. poll for an address and for sshd, bounded by ptcfg.BootTimeout;
//  3. open the SSH connection and every forward;
//  4. publish state running with the guest's address;
//  5. watch three things concurrently — the heartbeat, the session directory,
//     and the tart run child;
//  6. tear down when the session set has been empty for the debounce, or when
//     the VM dies, or on SIGTERM.
//
// A boot failure marks the instance dead and cleans up the clone before
// returning; the waiting plasticturtle shell reports it. Teardown is idempotent, because
// it can be entered from any of the three watchers at once.
func Run(ctx context.Context, p *Params, d Deps) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if p == nil {
		return errors.New("supervisor: nil parameters")
	}
	if err := p.validate(); err != nil {
		return err
	}
	if d.Tart == nil {
		return errors.New("supervisor: no tart client")
	}
	if d.Store == nil {
		return errors.New("supervisor: no state store")
	}
	if d.Logf == nil {
		d.Logf = func(string, ...any) {}
	}
	if d.Clock == nil {
		d.Clock = sys.RealClock()
	}
	if d.Creds.User == "" {
		d.Creds = sshx.DefaultCredentials()
	}
	if d.Trust == nil && p.Held == nil {
		ts, err := trust.Open(d.Store.TrustPath())
		if err != nil {
			return fmt.Errorf("supervisor: open trust database: %w", err)
		}
		d.Trust = ts
	}
	r := &run{
		p:         p,
		d:         d,
		clk:       d.Clock,
		stopped:   make(chan struct{}),
		childDone: make(chan struct{}),
		runStderr: &tailBuffer{max: runStderrTail},
	}
	return r.execute(ctx)
}

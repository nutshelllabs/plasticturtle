package sshx

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"

	"golang.org/x/crypto/ssh"

	"github.com/kenkeiter/plasticturtle/internal/ptcfg"
)

// run executes cmd on the guest without a PTY and returns its stdout.
//
// It is for pt's own setup probes, not for anything the user typed: the whole
// output is buffered, stderr is dropped, and a non-zero exit is an error rather
// than a status. Interactive is the path for user commands, and it is a
// separate function precisely because the two want opposite things from a
// failure.
func (c *Client) run(ctx context.Context, cmd string, stdin io.Reader) ([]byte, error) {
	sess, err := c.conn.NewSession()
	if err != nil {
		return nil, fmt.Errorf("ssh session: %w", err)
	}
	defer sess.Close()

	var out bytes.Buffer
	sess.Stdout = &out
	if stdin != nil {
		// Only a reader that reaches EOF may be handed to sess.Stdin: Run waits
		// for its stdin copier, so an endless reader would hang the call. Every
		// caller here passes a bytes.Reader.
		sess.Stdin = stdin
	}

	// Cancellation is expressed by closing the channel, the same way Interactive
	// does it — crypto/ssh has no context-aware Run.
	stop := context.AfterFunc(ctx, func() { _ = sess.Close() })
	defer stop()

	if err := sess.Run(cmd); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return out.Bytes(), fmt.Errorf("guest command: %w", ctxErr)
		}
		var exitErr *ssh.ExitError
		if errors.As(err, &exitErr) {
			return out.Bytes(), fmt.Errorf("guest command exited %d", exitErr.ExitStatus())
		}
		return out.Bytes(), fmt.Errorf("guest command: %w", err)
	}
	return out.Bytes(), nil
}

// ErrNoSession is RunCommand failing before the command was sent: the
// connection could not open a session, so nothing ran on the guest.
var ErrNoSession = errors.New("ssh: could not open a session")

// RunCommand runs cmd on the guest without a PTY, discarding its output, and
// reports the remote exit status apart from transport failure: err is non-nil
// only when no exit status came back (the session could not be opened, the
// connection dropped, or ctx ended), and status is meaningful only when err is
// nil.
//
// It is for pt's own short commands: the readiness probe and the guest
// shutdown a held stop asks for, which is expected to lose its connection.
func (c *Client) RunCommand(ctx context.Context, cmd string) (status int, err error) {
	sess, err := c.conn.NewSession()
	if err != nil {
		return 0, fmt.Errorf("%w: %v", ErrNoSession, err)
	}
	defer sess.Close()

	stop := context.AfterFunc(ctx, func() { _ = sess.Close() })
	defer stop()

	err = sess.Run(cmd)
	if ctxErr := ctx.Err(); ctxErr != nil && err != nil {
		return 0, fmt.Errorf("guest command: %w", ctxErr)
	}
	var exitErr *ssh.ExitError
	switch {
	case err == nil:
		return 0, nil
	case errors.As(err, &exitErr):
		return exitErr.ExitStatus(), nil
	}
	return 0, fmt.Errorf("guest command: %w", err)
}

// ProbeGuest is the one definition of a held guest being ready: a fresh dial
// to addr and a trivial command, both answered within ptcfg.GuestProbeTimeout.
// It returns nil when the guest is ready and otherwise says which step failed.
//
// Nothing weaker counts. tart list calls a hung guest running, and on a real
// guest's second boot sshd accepts TCP for several seconds before it completes
// a handshake, so neither an open port nor an existing connection says that a
// caller can run a command now.
func ProbeGuest(ctx context.Context, addr string, creds Credentials) error {
	ctx, cancel := context.WithTimeout(ctx, ptcfg.GuestProbeTimeout)
	defer cancel()
	cl, err := Dial(ctx, addr, creds)
	if err != nil {
		return err
	}
	defer func() { _ = cl.Close() }()
	status, err := cl.RunCommand(ctx, "true")
	if err != nil {
		return err
	}
	if status != 0 {
		return fmt.Errorf("guest command %q exited %d", "true", status)
	}
	return nil
}

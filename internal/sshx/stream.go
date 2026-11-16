package sshx

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	"golang.org/x/crypto/ssh"
)

// Stream is the transport behind `plasticturtle vm exec`: one command, its
// three streams byte-exact and unbuffered, and a result that keeps the remote
// exit code, death by signal and a lost transport apart.
//
// It drives a raw session channel rather than ssh.Session for two reasons.
// Session's Setenv folds a refused env request and a broken connection into
// one error, and the caller must know which (a refusal is env_refused; nothing
// ran either way, but only one of them is the caller's configuration). And
// Session's Wait drops exit-signal's core-dumped flag. Neither is reachable
// through Session's API.

// EnvVar is one variable sent as an SSH env request.
type EnvVar struct{ Name, Value string }

// PTY asks for a pseudo-terminal of the given size. Under a PTY the guest's
// line discipline sits between the streams, so they are no longer byte-exact.
type PTY struct {
	Term          string
	Columns, Rows int
}

// StreamRequest is one command to run.
type StreamRequest struct {
	Command string
	Env     []EnvVar
	PTY     *PTY // nil: no PTY
	Stdin   io.Reader
	Stdout  io.Writer
	Stderr  io.Writer
}

// Outcome is how a remote command ended: Signal is empty for a normal exit
// with ExitCode, and otherwise names the signal ("TERM") that killed it.
type Outcome struct {
	ExitCode   int
	Signal     string
	CoreDumped bool
}

// EnvRefusedError is the guest's sshd refusing an env request (the name is not
// in its AcceptEnv). The session is closed before anything runs. It never
// carries the value.
type EnvRefusedError struct{ Name string }

func (e *EnvRefusedError) Error() string {
	return fmt.Sprintf("the guest refused environment variable %s (sshd AcceptEnv does not list it)", e.Name)
}

var (
	// ErrNotStarted wraps every failure in which the command certainly did not
	// run: the session could not be opened, a request was lost, or exec was
	// refused.
	ErrNotStarted = errors.New("the command was not started")
	// ErrTransportLost is the command having been started and the channel or
	// connection ending without an exit-status or exit-signal: whether and how
	// it finished is unknown.
	ErrTransportLost = errors.New("the connection ended before the command reported how it exited")
)

// Stream runs req.Command on a new session and returns how it ended.
//
// Every env request is sent with want-reply before the command starts, and
// any refusal closes the session first. Local stdin EOF closes the remote
// stdin. Stream returns once the remote command has exited and its stdout and
// stderr are fully written, without waiting for local stdin to reach EOF: the
// goroutine copying stdin is left blocked in its read, which is harmless in a
// process that is about to exit and is why it must own its reader.
//
// Cancelling ctx closes the channel, which reports as ErrTransportLost.
func (c *Client) Stream(ctx context.Context, req StreamRequest) (Outcome, error) {
	ch, reqs, err := c.conn.OpenChannel("session", nil)
	if err != nil {
		return Outcome{}, fmt.Errorf("%w: open session: %v", ErrNotStarted, err)
	}
	defer ch.Close()

	// The guest's requests (exit-status, exit-signal, keepalives) are drained
	// from here on: an unread request channel would stall the connection.
	type exit struct {
		outcome Outcome
		ok      bool
	}
	exited := make(chan exit, 1)
	go func() {
		var e exit
		for r := range reqs {
			switch r.Type {
			case "exit-status":
				var p struct{ Status uint32 }
				if ssh.Unmarshal(r.Payload, &p) == nil && !e.ok {
					e = exit{Outcome{ExitCode: int(p.Status)}, true}
				}
			case "exit-signal":
				var p struct {
					Signal     string
					CoreDumped bool
					Error      string
					Lang       string
				}
				if ssh.Unmarshal(r.Payload, &p) == nil {
					e = exit{Outcome{Signal: p.Signal, CoreDumped: p.CoreDumped}, true}
				}
			}
			if r.WantReply {
				_ = r.Reply(false, nil)
			}
		}
		exited <- e
	}()

	for _, v := range req.Env {
		ok, err := ch.SendRequest("env", true, ssh.Marshal(struct{ Name, Value string }{v.Name, v.Value}))
		if err != nil {
			return Outcome{}, fmt.Errorf("%w: env request: %v", ErrNotStarted, err)
		}
		if !ok {
			return Outcome{}, &EnvRefusedError{Name: v.Name}
		}
	}
	if req.PTY != nil {
		ok, err := ch.SendRequest("pty-req", true, ssh.Marshal(struct {
			Term          string
			Columns, Rows uint32
			Width, Height uint32
			Modes         string
		}{req.PTY.Term, uint32(req.PTY.Columns), uint32(req.PTY.Rows), 0, 0, string([]byte{0})}))
		if err != nil || !ok {
			return Outcome{}, fmt.Errorf("%w: the guest refused a pty (%v)", ErrNotStarted, err)
		}
	}
	ok, err := ch.SendRequest("exec", true, ssh.Marshal(struct{ Command string }{req.Command}))
	if err != nil || !ok {
		return Outcome{}, fmt.Errorf("%w: the guest refused the exec request (%v)", ErrNotStarted, err)
	}

	stop := context.AfterFunc(ctx, func() { _ = ch.Close() })
	defer stop()

	go func() {
		if req.Stdin != nil {
			_, _ = io.Copy(ch, req.Stdin)
		}
		_ = ch.CloseWrite()
	}()

	var out sync.WaitGroup
	copyOut := func(w io.Writer, r io.Reader) {
		defer out.Done()
		if w == nil {
			w = io.Discard
		}
		_, _ = io.Copy(w, r)
	}
	out.Add(2)
	go copyOut(req.Stdout, ch)
	go copyOut(req.Stderr, ch.Stderr())

	// The request channel closes when the channel does, which sshd does after
	// its exit report and EOF; the output copies end at that EOF.
	e := <-exited
	out.Wait()
	if !e.ok {
		return Outcome{}, ErrTransportLost
	}
	return e.outcome, nil
}

// CommandLine renders argv as the command string a guest login shell will
// parse back into exactly argv: each element single-quoted, joined by spaces,
// after `exec`. With workdir, the command first changes into it.
//
// OpenSSH's client joins its arguments with spaces unquoted, so the shell
// re-splits them; this does not.
func CommandLine(argv []string, workdir string) string {
	var b strings.Builder
	if workdir != "" {
		b.WriteString("cd -- " + shellQuote(workdir) + " && ")
	}
	b.WriteString("exec")
	for _, a := range argv {
		b.WriteString(" " + shellQuote(a))
	}
	return b.String()
}

// WorkdirProbe is the command that succeeds exactly when workdir exists and
// the guest user can change into it.
func WorkdirProbe(workdir string) string {
	return "cd -- " + shellQuote(workdir)
}

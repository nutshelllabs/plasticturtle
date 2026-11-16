package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"regexp"
	"strings"

	"github.com/spf13/cobra"
	"golang.org/x/sys/unix"
	"golang.org/x/term"

	"github.com/kenkeiter/plasticturtle/internal/headless"
	"github.com/kenkeiter/plasticturtle/internal/ptcfg"
	"github.com/kenkeiter/plasticturtle/internal/sshx"
	"github.com/kenkeiter/plasticturtle/internal/state"
)

// `vm exec` is the one verb whose stdout and stderr belong to someone else:
// they carry the remote command's streams, byte for byte, so its result goes
// in-band to --result-fd and its exit status mirrors the remote's. Nothing of
// pt's own is ever written to stdout, and once the remote command has started
// nothing is written to stderr either.

type execFlags struct {
	key      string
	workdir  string
	env      []string
	envFrom  []string
	tty      bool
	resultFD int
}

// execExitOther is the exit status for every outcome but a remote exit.
const execExitOther = 255

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func newVMExecCmd() *cobra.Command {
	f := &execFlags{resultFD: -1}
	c := &cobra.Command{
		Use:           "exec --key K [--workdir D] [--env K=V]... [--env-from K[=HOSTVAR]]... [--tty] [--result-fd N] -- argv...",
		Short:         "Run a command in a held vm, streaming its stdin, stdout and stderr",
		SilenceErrors: true,
		SilenceUsage:  true,
		Args:          cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			out, err := runExec(cmd, f, args)
			finishExec(cmd, f, out, err)
			return nil
		},
	}
	c.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error {
		finishExec(cmd, f, sshx.Outcome{}, headless.Errorf(headless.CodeUsage, "%v", err))
		return nil
	})
	fl := c.Flags()
	fl.StringVar(&f.key, "key", "", "the vm's key")
	fl.StringVar(&f.workdir, "workdir", "", "guest directory to run the command in")
	fl.StringArrayVar(&f.env, "env", nil, "set K=V in the command's environment (repeatable)")
	fl.StringArrayVar(&f.envFrom, "env-from", nil, "set K from this process's HOSTVAR (default K) (repeatable)")
	fl.BoolVar(&f.tty, "tty", false, "allocate a pty (streams are then not byte-exact)")
	fl.IntVar(&f.resultFD, "result-fd", -1, "write the result object to this inherited descriptor (>= 3)")
	return c
}

// runExec validates everything it can locally, then resolves the key, dials,
// and streams. Every error is a *headless.Error.
func runExec(cmd *cobra.Command, f *execFlags, args []string) (sshx.Outcome, error) {
	if f.resultFD != -1 {
		if err := checkResultFD(f.resultFD); err != nil {
			return sshx.Outcome{}, err
		}
	}
	if err := needKey(f.key); err != nil {
		return sshx.Outcome{}, err
	}
	switch dash := cmd.ArgsLenAtDash(); {
	case dash < 0 && len(args) > 0:
		return sshx.Outcome{}, headless.Errorf(headless.CodeUsage, "the command must follow --")
	case dash > 0:
		return sshx.Outcome{}, headless.Errorf(headless.CodeUsage, "unexpected argument %q before --", args[0])
	case len(args) == 0:
		return sshx.Outcome{}, headless.Errorf(headless.CodeUsage, "no command after --")
	}
	if cmd.Flags().Changed("workdir") && f.workdir == "" {
		return sshx.Outcome{}, headless.Errorf(headless.CodeInvalidArgument, "--workdir is empty")
	}
	env, err := execEnv(f.env, f.envFrom)
	if err != nil {
		return sshx.Outcome{}, err
	}
	line := sshx.CommandLine(args, f.workdir)
	if len(line) > headless.MaxCommandBytes {
		return sshx.Outcome{}, headless.Errorf(headless.CodeArgumentTooLarge,
			"the command string is %d bytes, over the %d-byte limit; pass large data on stdin", len(line), headless.MaxCommandBytes)
	}

	return withExecEnv(func(v *vmEnv) (sshx.Outcome, error) {
		ip, err := v.execTarget(f.key)
		if err != nil {
			return sshx.Outcome{}, err
		}
		req := sshx.StreamRequest{
			Command: line,
			Env:     env,
			Stdin:   cmd.InOrStdin(),
			Stdout:  cmd.OutOrStdout(),
			Stderr:  cmd.ErrOrStderr(),
		}
		if f.tty {
			restore := ttyRequest(&req)
			defer restore()
		}
		return v.exec(cmd.Context(), ip, f.workdir, req)
	})
}

func withExecEnv(fn func(v *vmEnv) (sshx.Outcome, error)) (sshx.Outcome, error) {
	v, err := newVMEnv()
	if err != nil {
		return sshx.Outcome{}, internalf("%v", err)
	}
	return fn(v)
}

// execEnv resolves --env and --env-from into the variables to send. Messages
// name a variable, never its value.
func execEnv(pairs, from []string) ([]sshx.EnvVar, error) {
	var out []sshx.EnvVar
	for _, p := range pairs {
		name, value, ok := strings.Cut(p, "=")
		if !ok {
			return nil, headless.Errorf(headless.CodeInvalidArgument, "--env %s: want NAME=VALUE", name)
		}
		if !envName.MatchString(name) {
			return nil, headless.Errorf(headless.CodeInvalidArgument, "--env: %q is not a valid variable name", name)
		}
		out = append(out, sshx.EnvVar{Name: name, Value: value})
	}
	for _, p := range from {
		name, hostVar, ok := strings.Cut(p, "=")
		if !ok {
			hostVar = name
		}
		if !envName.MatchString(name) {
			return nil, headless.Errorf(headless.CodeInvalidArgument, "--env-from: %q is not a valid variable name", name)
		}
		value, set := os.LookupEnv(hostVar)
		if !set {
			return nil, headless.Errorf(headless.CodeInvalidArgument, "--env-from %s: %s is not set in this environment", name, hostVar)
		}
		out = append(out, sshx.EnvVar{Name: name, Value: value})
	}
	return out, nil
}

func checkResultFD(fd int) error {
	if fd < 3 {
		return headless.Errorf(headless.CodeInvalidArgument, "--result-fd %d: must be 3 or more", fd)
	}
	if _, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0); err != nil {
		return headless.Errorf(headless.CodeInvalidArgument, "--result-fd %d: not an open descriptor", fd)
	}
	return nil
}

// execTarget resolves a key to its running guest's address under a short
// shared lock, so concurrent execs on one key never contend. It does not
// reconcile: a record whose supervisor is gone is simply not running.
func (v *vmEnv) execTarget(key string) (string, error) {
	id := state.HeldProjectID(key)
	lk, err := v.store.TryRLock(id, ptcfg.LockTimeout)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "", headless.Errorf(headless.CodeUnknownKey, "no vm with this key")
	case errors.Is(err, state.ErrLockBusy):
		return "", headless.Errorf(headless.CodeBusy, "another command holds this key's lock")
	case err != nil:
		return "", internalf("%v", err)
	}
	defer func() { _ = lk.Unlock() }()
	inst, err := v.store.ReadInstance(id)
	if err != nil {
		return "", internalf("%v", err)
	}
	if inst == nil || !inst.Held() {
		return "", headless.Errorf(headless.CodeUnknownKey, "no vm with this key")
	}
	if inst.State != state.StateRunning || inst.VMIP == "" || !state.Alive(inst.SupervisorPID, inst.SupervisorStart) {
		return "", headless.Errorf(headless.CodeNotRunning, "vm %s is not running", inst.InstanceName)
	}
	return inst.VMIP, nil
}

// exec opens the verb's own connection, checks the workdir, and streams.
func (v *vmEnv) exec(ctx context.Context, ip, workdir string, req sshx.StreamRequest) (sshx.Outcome, error) {
	dctx, cancel := context.WithTimeout(ctx, ptcfg.ExecDialTimeout)
	defer cancel()
	cl, err := v.dial(dctx, ip)
	if err != nil {
		return sshx.Outcome{}, headless.Errorf(headless.CodeGuestUnreachable, "%v", err)
	}
	defer func() { _ = cl.Close() }()

	if workdir != "" {
		status, err := cl.RunCommand(dctx, sshx.WorkdirProbe(workdir))
		if err != nil {
			return sshx.Outcome{}, headless.Errorf(headless.CodeGuestUnreachable, "workdir probe: %v", err)
		}
		if status != 0 {
			return sshx.Outcome{}, headless.Errorf(headless.CodeWorkdirNotFound, "cannot change into %s in the guest", workdir)
		}
	}

	out, err := cl.Stream(ctx, req)
	var refused *sshx.EnvRefusedError
	switch {
	case err == nil:
		return out, nil
	case errors.As(err, &refused):
		return out, headless.Errorf(headless.CodeEnvRefused, "%v", err)
	case errors.Is(err, sshx.ErrTransportLost):
		return out, headless.Errorf(headless.CodeTransportLost, "%v", err)
	default:
		return out, headless.Errorf(headless.CodeGuestUnreachable, "%v", err)
	}
}

// ttyRequest asks for a pty sized like the local terminal, and puts that
// terminal in raw mode so the guest's line discipline is the only one.
func ttyRequest(req *sshx.StreamRequest) (restore func()) {
	pty := &sshx.PTY{Term: os.Getenv("TERM"), Columns: 80, Rows: 24}
	if pty.Term == "" {
		pty.Term = "xterm-256color"
	}
	req.PTY = pty
	in, ok := req.Stdin.(*os.File)
	if !ok || !term.IsTerminal(int(in.Fd())) {
		return func() {}
	}
	fd := int(in.Fd())
	if w, h, err := term.GetSize(fd); err == nil {
		pty.Columns, pty.Rows = w, h
	}
	st, err := term.MakeRaw(fd)
	if err != nil {
		return func() {}
	}
	return func() { _ = term.Restore(fd, st) }
}

// The result object. Its shapes are the documented contract.
type (
	execExit struct {
		Result   string `json:"result"`
		ExitCode int    `json:"exit_code"`
	}
	execSignal struct {
		Result     string `json:"result"`
		Signal     string `json:"signal"`
		CoreDumped bool   `json:"core_dumped"`
	}
	execError struct {
		Result string            `json:"result"`
		Error  map[string]string `json:"error"`
	}
)

// finishExec reports the outcome: the result object to --result-fd when there
// is one, a failure before the command started to stderr when there is not,
// and the exit status either way.
func finishExec(cmd *cobra.Command, f *execFlags, out sshx.Outcome, err error) {
	var result any
	switch {
	case err != nil:
		exitStatus = execExitOther
		result = execError{Result: "error", Error: map[string]string{"code": string(headless.CodeOf(err)), "message": err.Error()}}
	case out.Signal != "":
		exitStatus = execExitOther
		result = execSignal{Result: "signal", Signal: out.Signal, CoreDumped: out.CoreDumped}
	default:
		exitStatus = out.ExitCode
		result = execExit{Result: "exit", ExitCode: out.ExitCode}
	}

	if f.resultFD != -1 && checkResultFD(f.resultFD) == nil {
		w := os.NewFile(uintptr(f.resultFD), "result-fd")
		if b, mErr := json.Marshal(result); mErr == nil {
			_, _ = w.Write(append(b, '\n'))
		}
		_ = w.Close()
		return
	}
	if err == nil || headless.CodeOf(err) == headless.CodeTransportLost {
		return // the remote command ran: its stderr is not ours to add to
	}
	reportExecError(cmd.ErrOrStderr(), err)
}

func reportExecError(w io.Writer, err error) {
	if jsonOutput() {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error": map[string]string{"code": string(headless.CodeOf(err)), "message": err.Error()},
		})
		return
	}
	fmt.Fprintf(w, "error: %s: %v\n", headless.CodeOf(err), err)
}

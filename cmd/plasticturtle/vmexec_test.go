package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/kenkeiter/plasticturtle/internal/headless"
	"github.com/kenkeiter/plasticturtle/internal/sshx"
)

// execWorld is a vmWorld with one running held vm whose guest is an
// in-process ssh server.
type execWorld struct {
	*vmWorld
	srv   *sshx.TestServer
	dials atomic.Int32
}

const execKey = "owner/exec"

func newExecWorld(t *testing.T) *execWorld {
	t.Helper()
	w := &execWorld{vmWorld: newVMWorld(t)}
	w.wantOK(openCfg, "create", "--key", execKey, "--config", "-")
	creds := sshx.Credentials{User: "admin", Password: "admin"}
	srv, err := sshx.NewTestServer(creds)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	w.srv = srv
	w.v.dial = func(ctx context.Context, ip string) (*sshx.Client, error) {
		w.dials.Add(1)
		return sshx.Dial(ctx, srv.Addr(), creds)
	}
	return w
}

type execRun struct {
	exit           int
	stdout, stderr string
	result         map[string]any // nil: nothing written to --result-fd
}

// exec runs `vm exec` with --result-fd on a pipe unless noFD.
func (w *execWorld) exec(stdin string, noFD bool, args ...string) execRun {
	w.t.Helper()
	var r, wr *os.File
	if !noFD {
		var err error
		r, wr, err = os.Pipe()
		if err != nil {
			w.t.Fatal(err)
		}
		defer r.Close()
		// The verb closes the descriptor it is given, so it gets its own.
		dup, err := unix.Dup(int(wr.Fd()))
		if err != nil {
			w.t.Fatal(err)
		}
		args = append([]string{"--result-fd", strconv.Itoa(dup)}, args...)
	}
	exitStatus = 0
	defer func() { exitStatus = 0; global = globalFlags{} }()
	root := newRootCmd()
	root.SetArgs(append([]string{"vm", "exec"}, args...))
	root.SetIn(strings.NewReader(stdin))
	var out, errOut bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&errOut)
	if err := root.Execute(); err != nil {
		w.t.Fatalf("exec %v: Execute returned %v", args, err)
	}
	run := execRun{exit: exitStatus, stdout: out.String(), stderr: errOut.String()}
	if wr != nil {
		_ = wr.Close()
		raw, _ := io.ReadAll(r)
		if len(raw) > 0 {
			if !bytes.HasSuffix(raw, []byte("\n")) || bytes.Count(raw, []byte("\n")) != 1 {
				w.t.Errorf("result fd got %q, want one JSON line", raw)
			}
			if err := json.Unmarshal(raw, &run.result); err != nil {
				w.t.Errorf("result fd: %v: %q", err, raw)
			}
		}
	}
	return run
}

func (w *execWorld) wantError(run execRun, code headless.Code) {
	w.t.Helper()
	e, _ := run.result["error"].(map[string]any)
	if run.exit != 255 || run.result["result"] != "error" || e == nil || e["code"] != string(code) {
		w.t.Errorf("= exit %d result %v, want 255 and error %s", run.exit, run.result, code)
	}
}

func TestVMExecResults(t *testing.T) {
	w := newExecWorld(t)
	var cmds []string
	w.srv.SetExecCallHandler(func(c *sshx.ExecCall) sshx.ExecEnd {
		cmds = append(cmds, c.Command)
		in, _ := io.ReadAll(c.Stdin)
		_, _ = c.Stdout.Write(append([]byte("out:"), in...))
		_, _ = io.WriteString(c.Stderr, "err")
		switch {
		case strings.Contains(c.Command, "'sig'"):
			return sshx.ExecEnd{Signal: "TERM"}
		case strings.Contains(c.Command, "'drop'"):
			return sshx.ExecEnd{Drop: true}
		}
		return sshx.ExecEnd{Status: 42}
	})

	run := w.exec("in", false, "--key", execKey, "--", "printf", "a b", "")
	if run.exit != 42 || run.stdout != "out:in" || run.stderr != "err" ||
		!reflect.DeepEqual(run.result, map[string]any{"result": "exit", "exit_code": 42.0}) {
		t.Errorf("exit: %+v", run)
	}
	if cmds[0] != "exec 'printf' 'a b' ''" {
		t.Errorf("command = %q", cmds[0])
	}

	run = w.exec("", false, "--key", execKey, "--", "sig")
	if run.exit != 255 || !reflect.DeepEqual(run.result, map[string]any{"result": "signal", "signal": "TERM", "core_dumped": false}) {
		t.Errorf("signal: %+v", run)
	}

	// A lost transport adds nothing to the remote's streams, even under --json.
	run = w.exec("", false, "--json", "--key", execKey, "--", "drop")
	w.wantError(run, headless.CodeTransportLost)
	if run.stdout != "out:" || run.stderr != "err" {
		t.Errorf("transport_lost streams: %+v", run)
	}
	run = w.exec("", true, "--json", "--key", execKey, "--", "drop")
	if run.exit != 255 || run.stderr != "err" {
		t.Errorf("transport_lost without --result-fd: %+v", run)
	}
}

func TestVMExecEnv(t *testing.T) {
	w := newExecWorld(t)
	w.srv.SetAcceptEnv("ACCEPTED")
	var ran atomic.Int32
	w.srv.SetExecCallHandler(func(c *sshx.ExecCall) sshx.ExecEnd {
		ran.Add(1)
		_, _ = io.WriteString(c.Stdout, c.Env["ACCEPTED"])
		return sshx.ExecEnd{}
	})
	t.Setenv("PT_TEST_HOSTVAR", "from-host")

	run := w.exec("", false, "--key", execKey, "--env-from", "ACCEPTED=PT_TEST_HOSTVAR", "--", "x")
	if run.exit != 0 || run.stdout != "from-host" {
		t.Errorf("env-from: %+v", run)
	}
	run = w.exec("", false, "--key", execKey, "--env", "ACCEPTED=v=1", "--", "x")
	if run.exit != 0 || run.stdout != "v=1" {
		t.Errorf("env: %+v", run)
	}

	before := ran.Load()
	run = w.exec("", false, "--key", execKey, "--env", "ACCEPTED=a", "--env", "REFUSED=secret", "--", "x")
	w.wantError(run, headless.CodeEnvRefused)
	if msg := run.result["error"].(map[string]any)["message"].(string); !strings.Contains(msg, "REFUSED") || strings.Contains(msg, "secret") {
		t.Errorf("env_refused message %q", msg)
	}
	if ran.Load() != before {
		t.Error("the command ran after an env refusal")
	}

	for _, args := range [][]string{
		{"--env-from", "ACCEPTED=PT_TEST_UNSET_VAR"},
		{"--env", "1BAD=x"},
		{"--env", "NOEQUALS"},
	} {
		w.wantError(w.exec("", false, append(append([]string{"--key", execKey}, args...), "--", "x")...), headless.CodeInvalidArgument)
	}
}

func TestVMExecWorkdir(t *testing.T) {
	w := newExecWorld(t)
	var main []string
	w.srv.SetExecCallHandler(func(c *sshx.ExecCall) sshx.ExecEnd {
		if !strings.Contains(c.Command, "&&") { // the probe
			if strings.Contains(c.Command, "missing") {
				return sshx.ExecEnd{Status: 1}
			}
			return sshx.ExecEnd{}
		}
		main = append(main, c.Command)
		return sshx.ExecEnd{}
	})
	if run := w.exec("", false, "--key", execKey, "--workdir", "/Users/admin/my dir", "--", "pwd"); run.exit != 0 {
		t.Errorf("workdir ok: %+v", run)
	}
	if len(main) != 1 || main[0] != "cd -- '/Users/admin/my dir' && exec 'pwd'" {
		t.Errorf("main command = %q", main)
	}
	w.wantError(w.exec("", false, "--key", execKey, "--workdir", "/missing", "--", "pwd"), headless.CodeWorkdirNotFound)
	if len(main) != 1 {
		t.Errorf("the command ran in a missing workdir: %q", main)
	}
}

func TestVMExecArgumentCeiling(t *testing.T) {
	w := newExecWorld(t)
	// "exec 'x' '" + n bytes + "'" is MaxCommandBytes when n = Max - 11.
	at := strings.Repeat("a", headless.MaxCommandBytes-len("exec 'x' ''"))
	if run := w.exec("", false, "--key", execKey, "--", "x", at); run.exit != 0 {
		t.Errorf("at the ceiling: exit %d %v", run.exit, run.result)
	}
	dials := w.dials.Load()
	w.wantError(w.exec("", false, "--key", execKey, "--", "x", at+"a"), headless.CodeArgumentTooLarge)
	if w.dials.Load() != dials {
		t.Error("an oversized command dialed the guest")
	}
}

func TestVMExecRefusals(t *testing.T) {
	w := newExecWorld(t)
	w.wantError(w.exec("", false, "--key", "nobody", "--", "x"), headless.CodeUnknownKey)
	w.wantError(w.exec("", false, "--key", execKey, "x"), headless.CodeUsage)
	w.wantError(w.exec("", false, "--key", execKey, "--"), headless.CodeUsage)
	w.wantError(w.exec("", false, "--key", execKey, "--bogus", "--", "x"), headless.CodeUsage)
	w.wantError(w.exec("", false, "--", "x"), headless.CodeUsage)

	// Without --result-fd a failure before the start goes to stderr, never
	// stdout: one envelope under --json, a line otherwise.
	run := w.exec("", true, "--json", "--key", execKey, "--result-fd", "1", "--", "x")
	var doc map[string]any
	if run.exit != 255 || run.stdout != "" || json.Unmarshal([]byte(run.stderr), &doc) != nil ||
		doc["error"].(map[string]any)["code"] != string(headless.CodeInvalidArgument) {
		t.Errorf("bad --result-fd: %+v", run)
	}
	if run := w.exec("", true, "--key", "nobody", "--", "x"); run.exit != 255 || run.stdout != "" || !strings.HasPrefix(run.stderr, "error: unknown_key:") {
		t.Errorf("human error: %+v", run)
	}

	w.wantOK("", "stop", "--key", execKey)
	if w.wantError(w.exec("", false, "--key", execKey, "--", "x"), headless.CodeNotRunning); w.dials.Load() != 0 {
		t.Error("exec dialed a stopped vm")
	}
}

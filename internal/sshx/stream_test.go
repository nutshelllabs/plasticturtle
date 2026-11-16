package sshx

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// awkward is argv that a naive space-join would mangle.
var awkward = []string{"printf", `%s\0`, "a b", "", `it's`, `"dq"`, "$HOME", "`id`", "x\ny", `back\slash`, "*", "-n", "\t"}

// TestCommandLineRoundTrips parses CommandLine's output with real shells, the
// way the guest's login shell does (zsh on macOS guests).
func TestCommandLineRoundTrips(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for _, sh := range []string{"/bin/sh", "/bin/zsh"} {
		if _, err := os.Stat(sh); err != nil {
			continue
		}
		for _, workdir := range []string{"", dir} {
			out, err := exec.Command(sh, "-c", CommandLine(awkward, workdir)).Output()
			if err != nil {
				t.Fatalf("%s: %v", sh, err)
			}
			got := strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
			if !reflect.DeepEqual(got, awkward[2:]) {
				t.Errorf("%s (workdir %q) argv = %q, want %q", sh, workdir, got, awkward[2:])
			}
		}
		if exec.Command(sh, "-c", WorkdirProbe(dir)).Run() != nil {
			t.Errorf("%s: probe of an existing dir failed", sh)
		}
		if exec.Command(sh, "-c", WorkdirProbe(dir+"/missing dir")).Run() == nil {
			t.Errorf("%s: probe of a missing dir succeeded", sh)
		}
	}
}

func stream(t *testing.T, c *Client, req StreamRequest) (Outcome, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return c.Stream(ctx, req)
}

func TestStreamOutcomes(t *testing.T) {
	t.Parallel()
	srv, c := dialTestServer(t)
	srv.SetExecCallHandler(func(call *ExecCall) ExecEnd {
		switch call.Command {
		case "exit":
			return ExecEnd{Status: 42}
		case "signal":
			return ExecEnd{Signal: "TERM", CoreDumped: true}
		default:
			return ExecEnd{Drop: true}
		}
	})
	if o, err := stream(t, c, StreamRequest{Command: "exit"}); err != nil || o != (Outcome{ExitCode: 42}) {
		t.Errorf("exit = %+v, %v", o, err)
	}
	if o, err := stream(t, c, StreamRequest{Command: "signal"}); err != nil || o != (Outcome{Signal: "TERM", CoreDumped: true}) {
		t.Errorf("signal = %+v, %v", o, err)
	}
	if _, err := stream(t, c, StreamRequest{Command: "drop"}); !errors.Is(err, ErrTransportLost) {
		t.Errorf("drop = %v, want ErrTransportLost", err)
	}
}

func TestStreamEnv(t *testing.T) {
	t.Parallel()
	srv, c := dialTestServer(t)
	srv.SetAcceptEnv("OK_VAR")
	var ran atomic.Int32
	srv.SetExecCallHandler(func(call *ExecCall) ExecEnd {
		ran.Add(1)
		_, _ = io.WriteString(call.Stdout, call.Env["OK_VAR"])
		return ExecEnd{}
	})

	var out bytes.Buffer
	_, err := stream(t, c, StreamRequest{Command: "x", Env: []EnvVar{{"OK_VAR", "v1"}, {"NOT_OK", "secret"}}, Stdout: &out})
	var refused *EnvRefusedError
	if !errors.As(err, &refused) || refused.Name != "NOT_OK" || strings.Contains(err.Error(), "secret") {
		t.Fatalf("err = %v, want env refused for NOT_OK without its value", err)
	}
	if ran.Load() != 0 {
		t.Fatal("the command ran after an env refusal")
	}

	if o, err := stream(t, c, StreamRequest{Command: "x", Env: []EnvVar{{"OK_VAR", "v1"}}, Stdout: &out}); err != nil || o.ExitCode != 0 || out.String() != "v1" {
		t.Errorf("accepted env: %+v %v, stdout %q", o, err, out.String())
	}
}

// TestStreamStreams checks byte-exact stdout and stderr, kept apart, and that
// local stdin EOF reaches the remote command (a cat ends only on EOF).
func TestStreamStreams(t *testing.T) {
	t.Parallel()
	srv, c := dialTestServer(t)
	srv.SetExecCallHandler(func(call *ExecCall) ExecEnd {
		_, _ = io.Copy(call.Stdout, call.Stdin)
		_, _ = io.WriteString(call.Stderr, "err\x00\xff")
		return ExecEnd{Status: 3}
	})
	in := make([]byte, 1<<20)
	for i := range in {
		in[i] = byte(i * 7)
	}
	var out, errOut bytes.Buffer
	o, err := stream(t, c, StreamRequest{Command: "cat", Stdin: bytes.NewReader(in), Stdout: &out, Stderr: &errOut})
	if err != nil || o.ExitCode != 3 {
		t.Fatalf("= %+v, %v", o, err)
	}
	if !bytes.Equal(out.Bytes(), in) || errOut.String() != "err\x00\xff" {
		t.Errorf("stdout %d bytes (equal %t), stderr %q", out.Len(), bytes.Equal(out.Bytes(), in), errOut.String())
	}
}

// TestStreamReturnsWhileStdinOpen: a remote exit ends Stream even though local
// stdin never reaches EOF.
func TestStreamReturnsWhileStdinOpen(t *testing.T) {
	t.Parallel()
	srv, c := dialTestServer(t)
	srv.SetExecCallHandler(func(*ExecCall) ExecEnd { return ExecEnd{Status: 7} })
	r, w := io.Pipe()
	defer w.Close()
	if o, err := stream(t, c, StreamRequest{Command: "x", Stdin: r}); err != nil || o.ExitCode != 7 {
		t.Errorf("= %+v, %v", o, err)
	}
}

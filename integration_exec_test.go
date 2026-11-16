//go:build integration

package integration

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/kenkeiter/plasticturtle/internal/headless"
	"github.com/kenkeiter/plasticturtle/internal/sshx"
)

// `vm exec` against a real guest. Run with
//
//	go test -count=1 -tags integration -run HeldVMExec -timeout 30m -v .

type execOut struct {
	exit           int
	stdout, stderr []byte
	result         map[string]any
}

func (o execOut) errCode() string {
	e, _ := o.result["error"].(map[string]any)
	s, _ := e["code"].(string)
	return s
}

// execCmd prepares `vm exec --result-fd 3 <args>` with a pipe on fd 3.
func (w *heldWorld) execCmd(stdin io.Reader, args ...string) (*exec.Cmd, *os.File) {
	w.t.Helper()
	r, wr, err := os.Pipe()
	if err != nil {
		w.t.Fatal(err)
	}
	c := exec.Command(w.bin, append([]string{"vm", "exec", "--result-fd", "3"}, args...)...)
	c.Env = append(os.Environ(), "XDG_STATE_HOME="+w.state)
	c.Stdin = stdin
	c.ExtraFiles = []*os.File{wr}
	return c, r
}

func (w *heldWorld) exec(stdin io.Reader, args ...string) execOut {
	w.t.Helper()
	c, r := w.execCmd(stdin, args...)
	defer r.Close()
	var out, errOut bytes.Buffer
	c.Stdout, c.Stderr = &out, &errOut
	start := time.Now()
	if err := c.Start(); err != nil {
		w.t.Fatal(err)
	}
	_ = c.ExtraFiles[0].Close()
	raw, _ := io.ReadAll(r)
	_ = c.Wait()
	o := execOut{exit: c.ProcessState.ExitCode(), stdout: out.Bytes(), stderr: errOut.Bytes()}
	if err := json.Unmarshal(raw, &o.result); err != nil {
		w.t.Fatalf("exec %.80q: result fd %q: %v (stderr %s)", args, raw, err, errOut.Bytes())
	}
	w.t.Logf("exec %.120q → exit %d in %s, result %s", args, o.exit, time.Since(start).Round(10*time.Millisecond), bytes.TrimSpace(raw))
	return o
}

func TestHeldVMExec(t *testing.T) {
	w := newHeldWorld(t)
	const key = "it/exec"
	created := w.create(key, `{"image":"`+w.image+`","network":{"policy":"open"}}`)
	ip, _ := created["ip"].(string)
	k := []string{"--key", key}
	run := func(stdin io.Reader, argv ...string) execOut {
		return w.exec(stdin, append(append(k, "--"), argv...)...)
	}

	t.Run("bytes", func(t *testing.T) {
		data := make([]byte, 100<<20)
		_, _ = rand.Read(data)
		sum := sha256.Sum256(data)
		want := hex.EncodeToString(sum[:])

		start := time.Now()
		o := run(bytes.NewReader(data), "shasum", "-a", "256")
		if got := strings.Fields(string(o.stdout)); o.exit != 0 || len(got) == 0 || got[0] != want {
			t.Errorf("host→guest: %q, want %s", o.stdout, want)
		}
		t.Logf("host→guest 100 MiB: %s", time.Since(start).Round(10*time.Millisecond))

		start = time.Now()
		o = run(bytes.NewReader(data), "cat")
		got := sha256.Sum256(o.stdout)
		if o.exit != 0 || hex.EncodeToString(got[:]) != want {
			t.Errorf("round trip: %d bytes, sha %x", len(o.stdout), got)
		}
		t.Logf("host→guest→host 100 MiB: %s", time.Since(start).Round(10*time.Millisecond))

		gen := run(nil, "sh", "-c", "head -c 104857600 /dev/urandom > /tmp/pt-it-rand && shasum -a 256 /tmp/pt-it-rand")
		start = time.Now()
		o = run(nil, "cat", "/tmp/pt-it-rand")
		got = sha256.Sum256(o.stdout)
		if f := strings.Fields(string(gen.stdout)); o.exit != 0 || len(o.stdout) != 100<<20 || len(f) == 0 || f[0] != hex.EncodeToString(got[:]) {
			t.Errorf("guest→host: %d bytes, sha %x, guest says %q", len(o.stdout), got, gen.stdout)
		}
		t.Logf("guest→host 100 MiB: %s", time.Since(start).Round(10*time.Millisecond))
		run(nil, "rm", "-f", "/tmp/pt-it-rand")
	})

	t.Run("exit codes", func(t *testing.T) {
		for _, n := range []int{0, 1, 42, 127, 254, 255} {
			o := run(nil, "sh", "-c", fmt.Sprintf("exit %d", n))
			if o.exit != n || o.result["result"] != "exit" || o.result["exit_code"] != float64(n) {
				t.Errorf("exit %d: %d %v", n, o.exit, o.result)
			}
		}
		if o := run(nil, "pt-no-such-command"); o.exit != 127 || o.result["result"] != "exit" {
			t.Errorf("unknown command: %d %v %s", o.exit, o.result, o.stderr)
		}
		o := run(nil, "sh", "-c", "kill -TERM $$")
		if o.exit != 255 || o.result["result"] != "signal" || o.result["signal"] != "TERM" || o.result["core_dumped"] != false {
			t.Errorf("signal: %d %v", o.exit, o.result)
		}
	})

	t.Run("argv", func(t *testing.T) {
		argv := []string{"a b", "", `it's`, `"dq"`, "$HOME", "`id`", "x\ny", `back\slash`, "*", "-n"}
		o := run(nil, append([]string{"printf", `%s\0`}, argv...)...)
		got := strings.Split(strings.TrimSuffix(string(o.stdout), "\x00"), "\x00")
		if o.exit != 0 || strings.Join(got, "|") != strings.Join(argv, "|") {
			t.Errorf("argv = %q, want %q", got, argv)
		}
	})

	t.Run("env", func(t *testing.T) {
		const name = "PT_IT_EXEC_TOKEN"
		value := fmt.Sprintf("tok-%d", time.Now().UnixNano())
		t.Setenv(name, value)
		if o := w.exec(nil, append(k, "--env-from", name, "--", "true")...); o.errCode() != "env_refused" || o.exit != 255 ||
			strings.Contains(fmt.Sprint(o.result), value) {
			t.Fatalf("unlisted name: %d %v", o.exit, o.result)
		}

		const dropIn = "/etc/ssh/sshd_config.d/050-pt-it-exec.conf"
		if o := run(nil, "sh", "-c", "echo 'AcceptEnv "+name+"' | sudo -n tee "+dropIn+" >/dev/null"); o.exit != 0 {
			t.Fatalf("writing the AcceptEnv drop-in: %d %s", o.exit, o.stderr)
		}
		t.Cleanup(func() { run(nil, "sudo", "-n", "rm", "-f", dropIn) })

		o := w.exec(nil, append(k, "--env-from", name, "--", "sh", "-c", `printf %s "$`+name+`" >&2; ps -axww -o args`)...)
		if o.exit != 0 || string(o.stderr) != value {
			t.Errorf("accepted env: %d stderr %q, want %q", o.exit, o.stderr, value)
		}
		if bytes.Contains(o.stdout, []byte(value)) || !bytes.Contains(o.stdout, []byte("ps -axww")) {
			t.Errorf("guest ps during the exec shows the value, or is not a process list:\n%s", o.stdout)
		}
	})

	t.Run("workdir", func(t *testing.T) {
		if o := w.exec(nil, append(k, "--workdir", "/usr/bin", "--", "pwd")...); o.exit != 0 || string(o.stdout) != "/usr/bin\n" {
			t.Errorf("workdir: %d %q", o.exit, o.stdout)
		}
		if o := w.exec(nil, append(k, "--workdir", "/no/such dir", "--", "pwd")...); o.errCode() != "workdir_not_found" || o.exit != 255 {
			t.Errorf("missing workdir: %d %v", o.exit, o.result)
		}
	})

	t.Run("ceiling", func(t *testing.T) {
		// sh -c 'printf %s "$1" | wc -c' sh <pad>, padded to exactly the ceiling.
		prefix := []string{"sh", "-c", `printf %s "$1" | wc -c`, "sh"}
		pad := headless.MaxCommandBytes - len(sshx.CommandLine(append(prefix, ""), ""))
		argv := append(prefix, strings.Repeat("a", pad))
		if n := len(sshx.CommandLine(argv, "")); n != headless.MaxCommandBytes {
			t.Fatalf("built %d bytes", n)
		}
		o := run(nil, argv...)
		if o.exit != 0 || strings.TrimSpace(string(o.stdout)) != strconv.Itoa(pad) {
			t.Errorf("at the ceiling: %d %q", o.exit, o.stdout)
		}
		argv[len(argv)-1] += "a"
		if o := run(nil, argv...); o.errCode() != "argument_too_large" || o.exit != 255 {
			t.Errorf("one byte over: %d %v", o.exit, o.result)
		}
		t.Logf("Go client ceiling: %d bytes (MaxCommandBytes %d)", goClientCeiling(t, ip), headless.MaxCommandBytes)
	})

	t.Run("concurrent", func(t *testing.T) {
		var wg sync.WaitGroup
		start := time.Now()
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				if o := run(nil, "sh", "-c", fmt.Sprintf("sleep 3; echo %d", i)); o.exit != 0 || strings.TrimSpace(string(o.stdout)) != strconv.Itoa(i) {
					t.Errorf("exec %d: %d %q %v", i, o.exit, o.stdout, o.result)
				}
			}(i)
		}
		wg.Wait()
		t.Logf("8 concurrent 3 s execs: %s", time.Since(start).Round(10*time.Millisecond))
	})

	t.Run("client kill", func(t *testing.T) {
		tag := strconv.Itoa(40000 + int(time.Now().UnixNano()%20000))
		c, r := w.execCmd(nil, append(k, "--", "sh", "-c", "ps -o pgid= -p $$; exec sleep "+tag)...)
		defer r.Close()
		stdout, _ := c.StdoutPipe()
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		_ = c.ExtraFiles[0].Close()
		line := make([]byte, 64)
		n, _ := stdout.Read(line)
		pgid := strings.TrimSpace(string(line[:n]))
		_ = c.Process.Signal(syscall.SIGKILL)
		_ = c.Wait()
		time.Sleep(3 * time.Second)

		if o := run(nil, "pgrep", "-f", "^sleep "+tag+"$"); o.exit != 0 {
			t.Fatalf("sleep %s is gone after the client's SIGKILL: %d %v", tag, o.exit, o.result)
		}
		if o := run(nil, "kill", "--", "-"+pgid); o.exit != 0 {
			t.Errorf("kill the process group %s: %d %s", pgid, o.exit, o.stderr)
		}
		time.Sleep(time.Second)
		if o := run(nil, "pgrep", "-f", "^sleep "+tag+"$"); o.exit != 1 {
			t.Errorf("sleep %s survived killing its process group: %d", tag, o.exit)
		}
	})
}

// goClientCeiling bisects, with this module's ssh client, the longest command
// string the guest's sshd accepts. An over-long exec request makes sshd drop
// the connection, so every probe dials afresh.
func goClientCeiling(t *testing.T, ip string) int {
	t.Helper()
	try := func(n int) bool {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		cl, err := sshx.Dial(ctx, net.JoinHostPort(ip, "22"), sshx.DefaultCredentials())
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		defer cl.Close()
		cmd := "exec true " + strings.Repeat("a", n-len("exec true "))
		o, err := cl.Stream(ctx, sshx.StreamRequest{Command: cmd})
		return err == nil && o.ExitCode == 0
	}
	lo, hi := headless.MaxCommandBytes, 300*1024 // lo passes, hi fails
	if !try(lo) || try(hi) {
		t.Fatalf("bisection bounds wrong: %d ok=%t, %d ok=%t", lo, try(lo), hi, try(hi))
	}
	for hi-lo > 1 {
		mid := (lo + hi) / 2
		if try(mid) {
			lo = mid
		} else {
			hi = mid
		}
	}
	return lo
}

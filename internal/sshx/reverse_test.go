package sshx

import (
	"errors"
	"io"
	"net"
	"strconv"
	"testing"
	"time"
)

// freePort returns a loopback port nothing is listening on right now. The
// test server binds a reverse forward's guest port in this process, so a test
// has to name one.
func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

func portOfListener(ln net.Listener) int { return ln.Addr().(*net.TCPAddr).Port }

// reverseOnFreePort opens a reverse forward from a free guest port to
// hostPort. Between freePort closing its probe and the test server binding
// the port, a parallel test's listener can take it, which the server reports
// as a refusal; a refusal here therefore picks another port.
func reverseOnFreePort(t *testing.T, c *Client, hostPort int) (*Tunnel, int) {
	t.Helper()
	for range 20 {
		vmPort := freePort(t)
		tun, err := c.Reverse(vmPort, hostPort, nil)
		if errors.Is(err, ErrReverseRefused) {
			continue
		}
		if err != nil {
			t.Fatalf("Reverse: %v", err)
		}
		return tun, vmPort
	}
	t.Fatal("Reverse: every free port picked was refused")
	return nil, 0
}

// roundTrip writes msg through addr and reads it back from an echo service.
func roundTrip(t *testing.T, addr, msg string) error {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		return err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(conn, msg); err != nil {
		return err
	}
	_ = conn.(*net.TCPConn).CloseWrite()
	got, err := io.ReadAll(conn)
	if err != nil {
		return err
	}
	if string(got) != msg {
		return errors.New("echoed " + strconv.Quote(string(got)))
	}
	return nil
}

func TestReversePipesGuestLoopbackToHostLoopback(t *testing.T) {
	t.Parallel()
	echo := startEcho(t)
	_, c := dialTestServer(t)

	tun, vmPort := reverseOnFreePort(t, c, portOfListener(echo))
	// Both ends are fixed to loopback: the guest listener's address is what
	// the request asked for, and nothing else was asked.
	if got, want := tun.Addr().String(), "127.0.0.1:"+strconv.Itoa(vmPort); got != want {
		t.Errorf("guest listener = %s, want %s", got, want)
	}
	if err := roundTrip(t, "127.0.0.1:"+strconv.Itoa(vmPort), "hello through the guest"); err != nil {
		t.Fatalf("round trip: %v", err)
	}

	if err := tun.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// cancel-tcpip-forward is asynchronous on the server side.
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if err := roundTrip(t, "127.0.0.1:"+strconv.Itoa(vmPort), "x"); err != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("guest port still forwards after Close")
		}
	}
}

func TestReverseRefusedByGuest(t *testing.T) {
	t.Parallel()
	_, c := dialTestServer(t)
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()

	_, err = c.Reverse(portOfListener(taken), 1, nil)
	if !errors.Is(err, ErrReverseRefused) {
		t.Fatalf("Reverse onto a taken guest port = %v, want ErrReverseRefused", err)
	}
}

func TestReverseHostDialFailureClosesOnlyThatConnection(t *testing.T) {
	t.Parallel()
	_, c := dialTestServer(t)
	hostPort := freePort(t)
	_, vmPort := reverseOnFreePort(t, c, hostPort)
	guest := "127.0.0.1:" + strconv.Itoa(vmPort)

	// Nothing on the host port: the guest connection is closed, not hung.
	if err := roundTrip(t, guest, "nobody home"); err == nil {
		t.Fatal("round trip succeeded with no host service")
	}

	// The forward itself survived: a host service that comes up is reached.
	ln, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(hostPort))
	if err != nil {
		t.Skipf("host port taken meanwhile: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { defer conn.Close(); _, _ = io.Copy(conn, conn) }()
		}
	}()
	if err := roundTrip(t, guest, "now it is"); err != nil {
		t.Fatalf("round trip after the host service started: %v", err)
	}
}

func TestKeepaliveAndDone(t *testing.T) {
	t.Parallel()
	srv, c := dialTestServer(t)
	if err := c.Keepalive(); err != nil {
		t.Fatalf("Keepalive on a live connection: %v", err)
	}
	select {
	case <-c.Done():
		t.Fatal("Done closed on a live connection")
	default:
	}

	srv.DropConnections()
	select {
	case <-c.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("Done not closed after the server dropped the connection")
	}
	if err := c.Keepalive(); err == nil {
		t.Fatal("Keepalive succeeded on a dropped connection")
	}
}

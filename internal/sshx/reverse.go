package sshx

import (
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"

	"github.com/kenkeiter/plasticturtle/internal/ptcfg"
)

// reverseHost is both ends of every reverse forward: the guest listens on its
// loopback and the host dials its own. Neither is a parameter, for the same
// reason requireLoopback exists for local forwards: a bug elsewhere must not be
// able to publish a guest listener on the guest's LAN or aim the guest at an
// arbitrary host address.
const reverseHost = "127.0.0.1"

// ErrReverseRefused is the guest's sshd declining a tcpip-forward request: the
// port is taken in the guest, privileged, or forwarding is disabled.
var ErrReverseRefused = errors.New("guest refused the remote forward")

// Reverse asks the guest's sshd to listen on 127.0.0.1:vmPort (a tcpip-forward
// request) and pipes every connection it accepts to host 127.0.0.1:hostPort.
//
// A failed host dial closes that one guest connection and is logged; the
// forward stays up, since the host service may simply not be listening yet.
// The forward lives as long as the connection: it ends with Close, with the
// client's Close, or when the connection drops, after which a caller that
// redials must ask again.
func (c *Client) Reverse(vmPort, hostPort int, logf func(string, ...any)) (*Tunnel, error) {
	guestAddr := net.JoinHostPort(reverseHost, strconv.Itoa(vmPort))
	hostAddr := net.JoinHostPort(reverseHost, strconv.Itoa(hostPort))
	if logf == nil {
		logf = func(string, ...any) {}
	}
	ln, err := c.conn.Listen("tcp", guestAddr)
	if err != nil {
		// crypto/ssh reports a refusal only as text; anything else is the
		// transport failing.
		if strings.Contains(err.Error(), "denied by peer") {
			return nil, fmt.Errorf("reverse forward guest %s: %w", guestAddr, ErrReverseRefused)
		}
		return nil, fmt.Errorf("reverse forward guest %s: %w", guestAddr, err)
	}
	t := &Tunnel{
		client:     c,
		ln:         ln,
		remoteAddr: hostAddr,
		logf:       logf,
		conns:      map[io.Closer]struct{}{},
		dial: func() (net.Conn, error) {
			return net.DialTimeout("tcp", hostAddr, ptcfg.TCPProbeTimeout)
		},
	}
	if err := t.start(nil); err != nil {
		return nil, fmt.Errorf("reverse forward guest %s: %w", guestAddr, err)
	}
	return t, nil
}

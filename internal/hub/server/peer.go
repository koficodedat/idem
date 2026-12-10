package server

import (
	"fmt"
	"net"
)

// PeerCheck says whether a connection may talk to the hub. It runs before any byte is read.
type PeerCheck func(net.Conn) error

// UIDOf reads the user id of the process on the other end of a connection.
type UIDOf func(net.Conn) (uint32, error)

// RequireUID accepts only connections whose peer has the given user id. A credential that cannot be read is a
// refusal: the check fails closed.
func RequireUID(want uint32, uidOf UIDOf) PeerCheck {
	return func(c net.Conn) error {
		got, err := uidOf(c)
		if err != nil {
			return fmt.Errorf("read peer credentials: %w", err)
		}
		if got != want {
			return fmt.Errorf("peer uid %d is not %d", got, want)
		}
		return nil
	}
}

// WithPeerCheck wraps a listener so that a connection that fails the check is closed before the HTTP server sees it.
func WithPeerCheck(ln net.Listener, check PeerCheck) net.Listener {
	return &peerListener{Listener: ln, check: check}
}

type peerListener struct {
	net.Listener
	check PeerCheck
}

func (p *peerListener) Accept() (net.Conn, error) {
	for {
		c, err := p.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if p.check(c) != nil {
			_ = c.Close()
			continue
		}
		return c, nil
	}
}

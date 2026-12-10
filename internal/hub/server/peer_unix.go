//go:build darwin || linux

package server

import (
	"errors"
	"net"
)

// peerUID gives read the connection's file descriptor while it is held still. Only a unix socket has peer
// credentials; anything else is an error.
func peerUID(c net.Conn, read func(fd int) (uint32, error)) (uint32, error) {
	uc, ok := c.(*net.UnixConn)
	if !ok {
		return 0, errors.New("not a unix socket connection")
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return 0, err
	}
	var uid uint32
	var inner error
	if err := raw.Control(func(fd uintptr) { uid, inner = read(int(fd)) }); err != nil {
		return 0, err
	}
	return uid, inner
}

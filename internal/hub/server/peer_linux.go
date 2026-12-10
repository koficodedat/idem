//go:build linux

package server

import (
	"net"

	"golang.org/x/sys/unix"
)

// PeerUID is the user id of the process on the other end of a unix socket connection (SO_PEERCRED).
func PeerUID(c net.Conn) (uint32, error) {
	return peerUID(c, func(fd int) (uint32, error) {
		cred, err := unix.GetsockoptUcred(fd, unix.SOL_SOCKET, unix.SO_PEERCRED)
		if err != nil {
			return 0, err
		}
		return cred.Uid, nil
	})
}

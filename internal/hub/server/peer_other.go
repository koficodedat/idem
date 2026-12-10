//go:build !darwin && !linux

package server

import (
	"errors"
	"net"
)

// PeerUID is not available here, so every connection fails the peer check and the hub serves nobody. idem's hub
// runs on macOS and Linux.
func PeerUID(net.Conn) (uint32, error) {
	return 0, errors.New("peer credentials are not supported on this system")
}

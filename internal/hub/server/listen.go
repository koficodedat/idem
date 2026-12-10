package server

import (
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"

	"github.com/koficodedat/idem/internal/hub/store"
)

// SocketName is the socket file inside the state directory.
const SocketName = "hub.sock"

// maxSocketPath is the shortest sun_path limit of the systems the hub runs on (macOS: 104 bytes including the NUL).
const maxSocketPath = 103

// Listen makes the state directory 0700 and the socket 0600 and listens on it. The lock argument is the proof that
// this process is the only hub: only the lock holder removes or creates the socket file (plan 2.1), so a client or a
// second hub can never pull it out from under a running hub.
//
// A file left at the path by a dead hub is replaced. A path that holds anything but a socket is left alone and
// reported.
func Listen(dir string, lock *store.Lock) (net.Listener, error) {
	if lock == nil {
		return nil, errors.New("listen: the instance lock is required")
	}
	sock := filepath.Join(dir, SocketName)
	if len(sock) > maxSocketPath {
		return nil, fmt.Errorf("the socket path is too long (%d bytes, at most %d): %s; set IDEM_STATE_DIR to a shorter directory", len(sock), maxSocketPath, sock)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, err
	}
	if err := removeStale(sock); err != nil {
		return nil, err
	}
	ln, err := net.Listen("unix", sock)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(sock, 0o600); err != nil {
		ln.Close()
		return nil, err
	}
	return ln, nil
}

// removeStale deletes a socket file nobody listens on. The caller holds the instance lock, so no live hub owns it.
func removeStale(path string) error {
	st, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if st.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("%s exists and is not a socket; not removing it", path)
	}
	return os.Remove(path)
}

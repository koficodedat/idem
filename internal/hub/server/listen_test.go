package server

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/hub/store"
)

// shortDir is a state directory with a short path: a unix socket path may hold only about 100 bytes, and t.TempDir
// puts the test name in the path.
func shortDir(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("", "ih")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	return d
}

func lockedDir(t *testing.T) (string, *store.Lock) {
	t.Helper()
	dir := shortDir(t)
	l, err := store.AcquireLock(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(l.Release)
	return dir, l
}

func TestListenMakesASocketOnlyTheOwnerCanUse(t *testing.T) {
	dir, l := lockedDir(t)
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	ln, err := Listen(dir, l)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	sock := filepath.Join(dir, SocketName)
	st, err := os.Stat(sock)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode()&os.ModeSocket == 0 || st.Mode().Perm() != 0o600 {
		t.Errorf("socket mode %v, want a 0600 socket", st.Mode())
	}
	if d, _ := os.Stat(dir); d.Mode().Perm() != 0o700 {
		t.Errorf("state dir mode %v, want 0700", d.Mode().Perm())
	}
}

// The hub that holds the lock is the only one that may remove a socket file (plan 2.1).
func TestListenReplacesAStaleSocketOfADeadHub(t *testing.T) {
	dir, l := lockedDir(t)
	sock := filepath.Join(dir, SocketName)
	dead, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	dead.(*net.UnixListener).SetUnlinkOnClose(false)
	dead.Close() // the file stays, nobody listens: what a crashed hub leaves
	if _, err := os.Stat(sock); err != nil {
		t.Fatal(err)
	}
	ln, err := Listen(dir, l)
	if err != nil {
		t.Fatalf("a stale socket must be replaced: %v", err)
	}
	ln.Close()
}

func TestListenRefusesToRemoveAFileThatIsNotASocket(t *testing.T) {
	dir, l := lockedDir(t)
	sock := filepath.Join(dir, SocketName)
	if err := os.WriteFile(sock, []byte("precious"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Listen(dir, l); err == nil {
		t.Fatal("must not delete a regular file")
	}
	if b, _ := os.ReadFile(sock); string(b) != "precious" {
		t.Error("the file was touched")
	}
}

func TestListenNeedsTheLock(t *testing.T) {
	if _, err := Listen(shortDir(t), nil); err == nil {
		t.Fatal("Listen without the instance lock must fail")
	}
}

func TestListenSaysWhenThePathIsTooLong(t *testing.T) {
	dir, l := lockedDir(t)
	long := filepath.Join(dir, "a-very-long-directory-name-that-goes-on-and-on-and-on-and-on-and-on-and-on-and-on-and-on-and-on")
	if err := os.Mkdir(long, 0o700); err != nil {
		t.Fatal(err)
	}
	_, err := Listen(long, l)
	if err == nil || !strings.Contains(err.Error(), "too long") {
		t.Fatalf("want a clear 'too long' error, got %v", err)
	}
}

func TestServeAnswersOverTheSocketAndStopsOnShutdown(t *testing.T) {
	dir, l := lockedDir(t)
	ln, err := Listen(dir, l)
	if err != nil {
		t.Fatal(err)
	}
	r := newRig(t)
	done := make(chan error, 1)
	go func() { done <- r.srv.Serve(ln) }()
	c := &http.Client{Transport: &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
		return net.Dial("unix", filepath.Join(dir, SocketName))
	}}}
	resp, err := c.Get("http://hub/v1/hello")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
	if err := r.srv.Shutdown(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("serve returned %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after Shutdown")
	}
}

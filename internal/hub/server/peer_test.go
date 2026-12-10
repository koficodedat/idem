package server

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// The real credential lookup: the process on the other end of a unix socket is this test, so its uid is ours.
func TestPeerUIDOfARealConnectionIsOurs(t *testing.T) {
	sock := filepath.Join(shortDir(t), "p.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		c, _ := ln.Accept()
		accepted <- c
	}()
	c, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	srvSide := <-accepted
	defer srvSide.Close()
	uid, err := PeerUID(srvSide)
	if err != nil {
		t.Fatal(err)
	}
	if int(uid) != os.Getuid() {
		t.Errorf("peer uid %d, want %d", uid, os.Getuid())
	}
}

func TestPeerUIDOfANonUnixConnFails(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	if _, err := PeerUID(a); err == nil {
		t.Fatal("a pipe has no credentials; the check must fail closed")
	}
}

// serveWith serves a handler on a unix socket behind the peer check and returns a client for it.
func serveWith(t *testing.T, check PeerCheck, hits *int) *http.Client {
	t.Helper()
	sock := filepath.Join(shortDir(t), "p.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	hs := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		*hits++
		io.WriteString(w, "ok")
	}))
	hs.Listener.Close() // the TCP listener httptest opened; this server speaks on the unix socket
	hs.Listener = WithPeerCheck(ln, check)
	hs.Start()
	t.Cleanup(hs.Close)
	return &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{
		DisableKeepAlives: true,
		DialContext:       func(context.Context, string, string) (net.Conn, error) { return net.Dial("unix", sock) },
	}}
}

func TestAConnectionFromAnotherUserNeverReachesTheHandler(t *testing.T) {
	var hits int
	stub := func(net.Conn) (uint32, error) { return uint32(os.Getuid()) + 1, nil } // some other user
	c := serveWith(t, RequireUID(uint32(os.Getuid()), stub), &hits)
	if resp, err := c.Get("http://hub/"); err == nil {
		resp.Body.Close()
		t.Fatal("the wrong uid got an answer")
	}
	if hits != 0 {
		t.Errorf("handler ran %d times for the wrong uid", hits)
	}
}

func TestAConnectionWhoseCredentialsCannotBeReadIsRefused(t *testing.T) {
	var hits int
	stub := func(net.Conn) (uint32, error) { return 0, errors.New("no credentials") }
	c := serveWith(t, RequireUID(uint32(os.Getuid()), stub), &hits)
	if resp, err := c.Get("http://hub/"); err == nil {
		resp.Body.Close()
		t.Fatal("fail closed: an unreadable credential must not pass")
	}
	if hits != 0 {
		t.Errorf("handler ran %d times", hits)
	}
}

func TestTheOwnersConnectionPasses(t *testing.T) {
	var hits int
	c := serveWith(t, RequireUID(uint32(os.Getuid()), PeerUID), &hits)
	resp, err := c.Get("http://hub/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if hits != 1 {
		t.Errorf("handler ran %d times, want 1", hits)
	}
}

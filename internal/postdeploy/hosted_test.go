package postdeploy

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// testHosted builds a fetcher that trusts the test server's certificate.
func testHosted(srv *httptest.Server, secure bool) Hosted {
	return newHosted(secure, srv.Client().Transport)
}

func TestHostedGet(t *testing.T) {
	var got http.Header
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		w.WriteHeader(202)
		_, _ = w.Write([]byte("hello"))
	}))
	defer srv.Close()
	status, body, err := testHosted(srv, true).Get(context.Background(), srv.URL+"/x")
	if err != nil || status != 202 || string(body) != "hello" {
		t.Fatalf("got %d %q %v", status, body, err)
	}
	if got.Get("Cache-Control") != "no-cache" || got.Get("Accept") == "" {
		t.Errorf("missing Accept or Cache-Control: %v", got)
	}
	for _, h := range []string{"Authorization", "Cookie", "Proxy-Authorization"} {
		if got.Get(h) != "" {
			t.Errorf("sent %s", h)
		}
	}
}

func TestHostedRefusesHTTP(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("request reached the server")
	}))
	defer srv.Close()
	if _, _, err := NewHosted().Get(context.Background(), srv.URL); err == nil {
		t.Fatal("want an error for an http URL")
	}
	if _, _, err := NewHosted().Get(context.Background(), "ftp://example.dev/"); err == nil {
		t.Fatal("want an error for a non-https URL")
	}
}

func TestHostedInsecureAllowsHTTP(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()
	status, body, err := NewHostedInsecure().Get(context.Background(), srv.URL)
	if err != nil || status != 200 || string(body) != "ok" {
		t.Fatalf("got %d %q %v", status, body, err)
	}
}

func TestHostedRedirects(t *testing.T) {
	other := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("redirect to another host was followed")
	}))
	defer other.Close()
	srv := httptest.NewTLSServer(nil)
	defer srv.Close()
	mux := http.NewServeMux()
	mux.HandleFunc("/same", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/final", http.StatusFound) })
	mux.HandleFunc("/final", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("final")) })
	mux.HandleFunc("/away", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, other.URL+"/x", http.StatusFound) })
	srv.Config.Handler = mux

	h := testHosted(srv, true)
	if _, body, err := h.Get(context.Background(), srv.URL+"/same"); err != nil || string(body) != "final" {
		t.Fatalf("same-host redirect: %q %v", body, err)
	}
	if _, _, err := h.Get(context.Background(), srv.URL+"/away"); err == nil {
		t.Fatal("want an error for a redirect to another host")
	}
}

func TestHostedBodyCap(t *testing.T) {
	size := 0
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(bytes.Repeat([]byte("a"), size))
	}))
	defer srv.Close()
	h := testHosted(srv, true)

	size = maxBody
	if _, body, err := h.Get(context.Background(), srv.URL); err != nil || len(body) != maxBody {
		t.Fatalf("exactly the cap: len %d, %v", len(body), err)
	}
	size = maxBody + 1
	_, _, err := h.Get(context.Background(), srv.URL)
	if err == nil || !strings.Contains(err.Error(), "4 MiB") {
		t.Fatalf("want a 4 MiB error, got %v", err)
	}
}

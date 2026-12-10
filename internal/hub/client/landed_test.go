package client

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/koficodedat/idem/internal/hub/api"
)

func TestLandedOnSendsTheRemoteAndTheSha(t *testing.T) {
	sock := sockPath(t)
	got := make(chan api.LandedRequest, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/landed", func(w http.ResponseWriter, r *http.Request) {
		var req api.LandedRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		got <- req
		_, _ = w.Write([]byte("{}"))
	})
	serve(t, sock, mux)
	c, err := Dial(context.Background(), fast(sock))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.LandedOn(context.Background(), "origin", sha1x); err != nil {
		t.Fatal(err)
	}
	if req := <-got; req.Remote != "origin" || req.Sha != sha1x {
		t.Errorf("request %+v", req)
	}
	if err := c.Landed(context.Background(), sha1x); err != nil {
		t.Fatal(err)
	}
	if req := <-got; req.Remote != "" || req.Sha != sha1x {
		t.Errorf("Landed must send no remote: %+v", req)
	}
}

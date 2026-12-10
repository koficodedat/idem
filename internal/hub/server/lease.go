package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
)

// maxVersion bounds the version string a holder reports. Real versions are a few characters.
const maxVersion = 64

// checkLease validates what a holder sends. The hub shows these strings to people and writes them to its log, so they
// are bounded and free of control characters.
func checkLease(q api.LeaseRequest) error {
	if q.Class != api.LeaseHeavy && q.Class != api.LeaseLight {
		return fmt.Errorf("class must be %q or %q, got %q", api.LeaseHeavy, api.LeaseLight, clip(string(q.Class)))
	}
	if err := checkPath(q.Cwd); err != nil {
		return errors.New(strings.Replace(err.Error(), "repo_path", "cwd", 1))
	}
	if q.Command == "" || len(q.Command) > maxField || hasControl(q.Command) {
		return errors.New("command must be 1 to 1024 printable characters")
	}
	if len(q.Version) > maxVersion || hasControl(q.Version) {
		return errors.New("version is malformed")
	}
	if q.Mem < 0 || q.PID < 0 {
		return errors.New("mem and pid must not be negative")
	}
	return nil
}

func hasControl(s string) bool {
	for _, c := range s {
		if c < 0x20 || c == 0x7f {
			return true
		}
	}
	return false
}

// leaseRepo says which repo a lease is for. A holder outside any repo stands for its own directory.
func (s *Server) leaseRepo(ctx context.Context, cwd string) api.RepoRef {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	dir, err := s.o.Resolver.CommonDir(ctx, cwd)
	if err != nil || dir == "" {
		return api.RepoRef{CommonDir: cwd, MainDir: cwd, Name: filepath.Base(cwd)}
	}
	main := dir
	if filepath.Base(dir) == ".git" {
		main = filepath.Dir(dir)
	}
	return api.RepoRef{CommonDir: dir, MainDir: main, Name: strings.TrimSuffix(filepath.Base(main), ".git")}
}

func (s *Server) logf(format string, args ...any) {
	if s.o.Logf != nil {
		s.o.Logf(format, args...)
	}
}

// openLease holds a lease for as long as the connection lives. It answers at once with an event stream: a `queued` frame
// each time a waiting heavy lease's place changes, then one `granted` frame, then silence until the client hangs up. The
// request's context ends when the client closes its end, whether it did so cleanly or died, and that is the only thing
// that gives the lease back.
func (s *Server) openLease(w http.ResponseWriter, r *http.Request) {
	if s.draining.Load() {
		writeError(w, http.StatusServiceUnavailable, api.CodeDraining, "the hub is restarting and takes no new leases; try again in a moment")
		return
	}
	var req api.LeaseRequest
	if !decodeBody(w, r, &req) {
		return
	}
	if err := checkLease(req); err != nil {
		writeError(w, http.StatusBadRequest, api.CodeBadRequest, err.Error())
		return
	}
	flush, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "", "streaming is not supported here")
		return
	}
	l, err := s.o.Engine.AcquireLease(req, s.leaseRepo(r.Context(), req.Cwd))
	if err != nil {
		writeError(w, http.StatusTooManyRequests, api.CodeBusy, err.Error())
		return
	}
	defer l.Close()
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	flush.Flush()

	info := l.Info()
	s.logf("lease %s asked: %s, idem %s, pid %d, repo %s, %s", info.ID, info.Class, versionText(info.Version), info.PID, info.Repo, clip(info.Command))
	tick := time.NewTicker(s.o.Poll)
	defer tick.Stop()
	told := -1
	for granted := false; !granted; {
		info = l.Info()
		if info.State == api.LeaseQueued && info.Place != told {
			if writeFrame(w, api.LeaseQueuedEvent, info) != nil {
				return
			}
			flush.Flush()
			told = info.Place
		}
		select {
		case <-l.Ready():
			granted = true
		case <-r.Context().Done():
			s.logf("lease %s left the line", info.ID)
			return
		case <-tick.C:
		}
	}
	info = l.Info()
	if writeFrame(w, api.LeaseGrantedEvent, info) != nil {
		return
	}
	flush.Flush()
	s.logf("lease %s granted after %v", info.ID, info.Granted.Sub(info.Asked).Round(time.Millisecond))
	held := time.Now()
	<-r.Context().Done()
	s.logf("lease %s ended after %v", info.ID, time.Since(held).Round(time.Second))
}

func versionText(v string) string {
	if v == "" {
		return "unknown"
	}
	return v
}

func (s *Server) listLeases(w http.ResponseWriter, _ *http.Request) {
	list := s.o.Engine.Leases()
	list.Hub = s.o.Version
	writeJSON(w, http.StatusOK, list)
}

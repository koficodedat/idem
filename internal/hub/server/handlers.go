package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"runtime"
	"strings"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/core"
)

func (s *Server) hello(w http.ResponseWriter, _ *http.Request) {
	h := api.Hello{Proto: api.Proto, Version: s.o.Version, Binary: s.o.Binary, PID: s.o.PID, PageURL: s.o.PageURL, PageToken: s.o.PageURL != "" && s.o.PageToken}
	if s.o.Checks != nil {
		h.Checks = s.o.Checks()
	}
	writeJSON(w, http.StatusOK, h)
}

// decodeBody reads one JSON object. Unknown keys are ignored, so a newer client can talk to this hub.
func decodeBody(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	if err := dec.Decode(v); err != nil {
		writeError(w, http.StatusBadRequest, api.CodeBadRequest, "bad request body: "+err.Error())
		return false
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) { // nothing but white space may follow the object
		writeError(w, http.StatusBadRequest, api.CodeBadRequest, "bad request body: unexpected data after the request")
		return false
	}
	return true
}

func (s *Server) submit(w http.ResponseWriter, r *http.Request) {
	if s.draining.Load() {
		writeError(w, http.StatusServiceUnavailable, api.CodeDraining, "the hub is restarting and takes no new runs; try again in a moment")
		return
	}
	var req api.SubmitRequest
	if !decodeBody(w, r, &req) {
		return
	}
	if err := checkRequest(req); err != nil {
		writeError(w, http.StatusBadRequest, api.CodeBadRequest, err.Error())
		return
	}
	run, err := s.o.Resolver.Resolve(r.Context(), req)
	if err == nil && s.o.Validator != nil {
		err = s.o.Validator.Validate(r.Context(), run)
	}
	if err != nil {
		fail(w, err)
		return
	}
	res, err := s.o.Engine.Submit(run)
	if errors.Is(err, core.ErrInvalid) {
		writeError(w, http.StatusBadRequest, api.CodeBadRequest, err.Error())
		return
	}
	warning := ""
	if err != nil {
		if res.Run.ID == "" {
			fail(w, err)
			return
		}
		warning = err.Error() // the run file is on disk: the push is gated, and the engine repairs the rest
	}
	// Accept on every request, duplicates too. It is repeatable, so it also finishes what an earlier request that
	// failed half way left undone, and no caller is told "accepted" for a run whose pin is not known to exist.
	// A worker may start in the instant before the pin is made; the commit is still on the pushed branch then.
	if s.o.Accepter != nil {
		if err := s.o.Accepter.Accept(res.Run); err != nil {
			// The run cannot be kept safe, so the push must not count on it. Ending it keeps the engine's books honest.
			_ = s.o.Engine.Cancel(res.Run.ID)
			fail(w, err)
			return
		}
	}
	cur, _ := s.o.Engine.Get(res.Run.ID)
	resp := api.SubmitResponse{Run: cur, Duplicate: res.Duplicate, Position: s.o.Engine.Place(cur.ID), Warning: warning}
	if cur.State == api.StateQueued {
		resp.Pause = s.o.Engine.Health().Pause // the run waits for the pause, not for its turn
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) list(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	sha := strings.ToLower(q.Get("sha"))
	if sha != "" && !shortRe.MatchString(sha) {
		writeError(w, http.StatusBadRequest, api.CodeBadRequest, "sha must be 7 to 64 hex characters")
		return
	}
	common := ""
	if repo := q.Get("repo"); repo != "" {
		var err error
		if common, err = s.o.Resolver.CommonDir(r.Context(), repo); err != nil {
			fail(w, err)
			return
		}
	}
	out := []api.Run{}
	for _, run := range s.o.Engine.Runs() {
		if (common == "" || run.Repo.CommonDir == common) && strings.HasPrefix(run.Sha, sha) {
			out = append(out, run)
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) get(w http.ResponseWriter, r *http.Request) {
	run, ok := s.o.Engine.Get(r.PathValue("id"))
	if !ok {
		writeError(w, http.StatusNotFound, api.CodeUnknownRun, "no run "+r.PathValue("id"))
		return
	}
	writeJSON(w, http.StatusOK, run)
}

func (s *Server) cancel(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	err := s.o.Engine.Cancel(id)
	if errors.Is(err, core.ErrUnknownRun) {
		writeError(w, http.StatusNotFound, api.CodeUnknownRun, "no run "+id)
		return
	}
	if err != nil {
		fail(w, err)
		return
	}
	run, _ := s.o.Engine.Get(id)
	writeJSON(w, http.StatusOK, run)
}

func (s *Server) landed(w http.ResponseWriter, r *http.Request) {
	var req api.LandedRequest
	if !decodeBody(w, r, &req) {
		return
	}
	if err := checkSha(req.Sha); err != nil {
		writeError(w, http.StatusBadRequest, api.CodeBadRequest, err.Error())
		return
	}
	if err := s.o.Engine.Nudge(strings.ToLower(req.Sha)); err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, struct{}{})
}

func (s *Server) branchDeleted(w http.ResponseWriter, r *http.Request) {
	var req api.BranchDeletedRequest
	if !decodeBody(w, r, &req) {
		return
	}
	if err := errors.Join(checkPath(req.RepoPath), checkRef(req.Ref)); err != nil {
		writeError(w, http.StatusBadRequest, api.CodeBadRequest, err.Error())
		return
	}
	common, err := s.o.Resolver.CommonDir(r.Context(), req.RepoPath)
	if err == nil {
		err = s.o.Engine.BranchDeleted(common, req.Ref)
	}
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, struct{}{})
}

func (s *Server) queue(w http.ResponseWriter, _ *http.Request) {
	runs := s.o.Engine.Runs()
	queued, place, wait := s.o.Engine.Queue()
	q := api.Queue{Proto: api.Proto, Running: []api.Run{}, Queued: queued, Place: place}
	for _, r := range runs {
		if r.State.Active() {
			q.Running = append(q.Running, r)
		}
	}
	for id, d := range wait {
		if q.WaitMs == nil {
			q.WaitMs = map[string]int64{}
		}
		q.WaitMs[id] = d.Milliseconds()
	}
	if q.Queued == nil {
		q.Queued = []api.Run{}
	}
	h := s.o.Engine.Health()
	q.Outbox, q.Pause = h.Outbox, h.Pause
	if q.Pause != nil {
		q.WaitMs = nil // a wait the hub knew before the pause means nothing until it starts again
	}
	writeJSON(w, http.StatusOK, q)
}

func (s *Server) health(w http.ResponseWriter, _ *http.Request) {
	h := s.o.Engine.Health()
	h.Goroutines = runtime.NumGoroutine()
	h.FDs = openFDs()
	writeJSON(w, http.StatusOK, h)
}

// openFDs counts this process's open descriptors through /dev/fd, which macOS and Linux both have. 0 means unknown.
func openFDs() int {
	ents, err := os.ReadDir("/dev/fd")
	if err != nil {
		return 0
	}
	return len(ents)
}

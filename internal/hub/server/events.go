package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
)

// EndEvent names the last frame of an event stream. Its data is the run as it stands.
const EndEvent = "end"

// events streams a run's event log as text/event-stream: one `data:` frame per event, then an `end` frame with the
// run when its outcome is decided. The hook of a default-branch push reads it to wait for the verdict. The stream
// ends at the outcome, not at done: done waits for GitHub to take the final status, and a held push must not hang
// on GitHub being down.
func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := s.o.Engine.Get(id); !ok {
		writeError(w, http.StatusNotFound, api.CodeUnknownRun, "no run "+id)
		return
	}
	flush, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "", "streaming is not supported here")
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	flush.Flush()

	sent := 0
	tick := time.NewTicker(s.o.Poll)
	defer tick.Stop()
	for {
		run, _ := s.o.Engine.Get(id)
		final := run.Outcome != api.OutcomeNone // read before the log, so the log holds everything up to the decision
		evs, err := s.o.Engine.Events(id)
		if err != nil {
			return
		}
		for ; sent < len(evs); sent++ {
			if writeFrame(w, "", evs[sent]) != nil {
				return
			}
		}
		if final {
			_ = writeFrame(w, EndEvent, run)
			flush.Flush()
			return
		}
		flush.Flush()
		select {
		case <-r.Context().Done():
			return
		case <-tick.C:
		}
	}
}

func writeFrame(w http.ResponseWriter, name string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if name != "" {
		if _, err := fmt.Fprintf(w, "event: %s\n", name); err != nil {
			return err
		}
	}
	_, err = fmt.Fprintf(w, "data: %s\n\n", b)
	return err
}

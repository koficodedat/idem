package server

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/koficodedat/idem/internal/hub/api"
)

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, api.ErrorBody{Error: msg, Code: code})
}

// fail answers for an error from the resolver, the validator or the engine: a refusal is the caller's to fix (422),
// anything else is the hub's (500).
func fail(w http.ResponseWriter, err error) {
	var ref *api.Refusal
	if errors.As(err, &ref) {
		writeError(w, http.StatusUnprocessableEntity, api.CodeRefused, ref.Reason)
		return
	}
	writeError(w, http.StatusInternalServerError, "", err.Error())
}

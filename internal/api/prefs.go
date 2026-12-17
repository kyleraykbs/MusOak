package api

import (
	"encoding/json"
	"io"
	"net/http"
	"regexp"
)

// prefKey is what a preference may be called: short, plain, and the client's
// own naming.
var prefKey = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_-]{0,39}$`)

// maxPrefBytes bounds one preference: settings, not storage.
const maxPrefBytes = 16 << 10

// handlePrefsGet answers every preference the account keeps, by key.
func (s *Server) handlePrefsGet(w http.ResponseWriter, r *http.Request) {
	user, ok := s.requireUser(w, r)
	if !ok {
		return
	}
	prefs, err := s.store.Prefs(r.Context(), user.ID)
	if err != nil {
		writeStoreError(w, err, "could not read the preferences")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"prefs": prefs})
}

// handlePrefPut keeps one preference: any JSON value, under a key the
// client names. The server does not read it.
func (s *Server) handlePrefPut(w http.ResponseWriter, r *http.Request) {
	user, ok := s.requireUser(w, r)
	if !ok {
		return
	}
	key := r.PathValue("key")
	if !prefKey.MatchString(key) {
		writeError(w, http.StatusBadRequest, "a preference key is a letter then up to 39 letters, digits, - or _")
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxPrefBytes+1))
	if err != nil {
		writeError(w, http.StatusBadRequest, "could not read the preference")
		return
	}
	if len(raw) > maxPrefBytes {
		writeError(w, http.StatusRequestEntityTooLarge, "a preference is at most 16 KiB")
		return
	}
	if !json.Valid(raw) {
		writeError(w, http.StatusBadRequest, "a preference is a JSON value")
		return
	}
	if err := s.store.SetPref(r.Context(), user.ID, key, json.RawMessage(raw)); err != nil {
		writeStoreError(w, err, "could not keep the preference")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

package api

import (
	"context"
	"crypto/subtle"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/kyleraykbs/MusOak/internal/auth"
)

// The server password: one password for the whole server, asked of every
// request before anything else when it is set.
//
// It is for a private server on a public address - a household's music behind
// a domain anybody can type - where accounts are not the point and a stranger
// should not even be able to look. It is the server's own, shared by everybody
// allowed to use it, and it is held in plain text by design: whoever has it is
// meant to have it.
//
// A request carries it in the X-MusOak-Password header. The web UI's proxy
// adds that header from a cookie for what a browser cannot set headers on -
// audio, images, the room socket - the same way it carries the session token.
//
// A request with a live session needs no password: the password guards signing
// up, joining as a guest and looking around without an account. Signing in to
// an account needs none either: whoever has an account is somebody the server
// already let in.
//
// And a device somebody with an account has been in on is never asked again:
// GET /api/v1/gate hands a device with a live session a gate pass, which it
// sends in place of the password from then on (the header and cookie are the
// same). A pass does not expire with the session, survives signing out and a
// change of the server password, and goes with its account. It signs nobody
// in. (2026-12-09: Lain, away for three weeks, came back to a session that had
// expired and was asked for the password.)

// serverPasswordHeader is where a request carries the server password.
const serverPasswordHeader = "X-MusOak-Password"

// gateOpenPaths are reachable without the server password: whether a server
// asks for one, and checking one, are how a client finds out what to ask.
// The API's description is the same on every MusOak server and says nothing
// about this one.
var gateOpenPaths = map[string]bool{
	"/healthz":             true,
	"/api/v1/gate":         true,
	"/api/v1/openapi.yaml": true,
	// Somebody with an account signs in without the server password.
	"/api/v1/auth/login": true,
}

// serverPasswordMatches reports whether a request carries the server password,
// or a gate pass.
func (s *Server) serverPasswordMatches(r *http.Request) bool {
	want := s.cfg.ServerPassword
	if want == "" {
		return true
	}
	got := r.Header.Get(serverPasswordHeader)
	if strings.HasPrefix(got, auth.GatePassPrefix) {
		return s.gatePassValid(r.Context(), got)
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

// passCacheFor is how long a pass found good is taken on trust; an account
// removed meanwhile keeps its device past the password for that long.
const passCacheFor = 10 * time.Minute

type passCache struct {
	mu    sync.Mutex
	known map[string]time.Time // pass hash -> when it was last found good
}

// gatePassValid checks a gate pass, remembering good ones for a while.
func (s *Server) gatePassValid(ctx context.Context, pass string) bool {
	hash := auth.HashToken(pass)
	s.passes.mu.Lock()
	checked, ok := s.passes.known[hash]
	s.passes.mu.Unlock()
	if ok && time.Since(checked) < passCacheFor {
		return true
	}
	valid, err := s.auth.GatePassValid(ctx, pass)
	if err != nil {
		s.logger.Warn("gate: pass lookup failed", "error", err)
		return false
	}
	s.passes.mu.Lock()
	defer s.passes.mu.Unlock()
	if !valid {
		delete(s.passes.known, hash)
		return false
	}
	if s.passes.known == nil {
		s.passes.known = map[string]time.Time{}
	}
	s.passes.known[hash] = time.Now()
	return true
}

// withServerPassword refuses every request without the server password or a
// session, when the server has one.
func (s *Server) withServerPassword(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.cfg.ServerPassword == "" || gateOpenPaths[r.URL.Path] ||
			s.currentUser(r) != nil || s.serverPasswordMatches(r) {
			next.ServeHTTP(w, r)
			return
		}
		writeJSON(w, http.StatusUnauthorized, map[string]any{
			"error":                  "this server asks for its password",
			"serverPasswordRequired": true,
		})
	})
}

type gateRequest struct {
	Password string `json:"password"`
}

// handleGate says whether the server asks this caller for a password (GET) -
// not one with a session or a pass - or checks one (POST): 204 when it is
// right, 401 when it is not. A GET from a live session on a device without a
// pass yet answers with one ("pass"), to send in place of the password.
func (s *Server) handleGate(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		if s.cfg.ServerPassword == "" {
			writeJSON(w, http.StatusOK, map[string]any{"required": false})
			return
		}
		carried := r.Header.Get(serverPasswordHeader)
		hasPass := strings.HasPrefix(carried, auth.GatePassPrefix) && s.gatePassValid(r.Context(), carried)
		user := s.currentUser(r)
		answer := map[string]any{"required": user == nil && !hasPass}
		if user != nil && !hasPass {
			pass, err := s.auth.IssueGatePass(r.Context(), user.ID)
			if err != nil {
				s.logger.Warn("gate: could not issue a pass", "error", err)
			} else {
				answer["pass"] = pass
			}
		}
		writeJSON(w, http.StatusOK, answer)
		return
	}
	var req gateRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if s.cfg.ServerPassword != "" &&
		subtle.ConstantTimeCompare([]byte(req.Password), []byte(s.cfg.ServerPassword)) != 1 {
		writeJSON(w, http.StatusUnauthorized, map[string]any{
			"error":                  "that is not this server's password",
			"serverPasswordRequired": true,
		})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

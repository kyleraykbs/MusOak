package api

import (
	"crypto/subtle"
	"net/http"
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
// A request with a live session needs no password: the password guards getting
// a session (signing in, signing up, joining as a guest) and looking around
// without one. So whoever was signed in when the password was turned on stays
// in, and changing the password does not sign anybody out.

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
}

// serverPasswordMatches reports whether a request carries the server password.
func (s *Server) serverPasswordMatches(r *http.Request) bool {
	want := s.cfg.ServerPassword
	if want == "" {
		return true
	}
	got := r.Header.Get(serverPasswordHeader)
	return subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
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
// not one with a session - or checks one (POST): 204 when it is right, 401
// when it is not.
func (s *Server) handleGate(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		required := s.cfg.ServerPassword != "" && s.currentUser(r) == nil
		writeJSON(w, http.StatusOK, map[string]bool{"required": required})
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

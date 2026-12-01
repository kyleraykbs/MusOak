package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/kyleraykbs/MusOak/internal/auth"
)

type credentialsRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

type userResponse struct {
	ID       string `json:"id"`
	Username string `json:"username"`
	// Guest is true for an account made for a visitor who has not signed up.
	Guest bool `json:"guest,omitempty"`
}

type guestRequest struct {
	Name string `json:"name"`
}

type authResponse struct {
	Token string       `json:"token"`
	User  userResponse `json:"user"`
}

func (s *Server) handleRegister(w http.ResponseWriter, r *http.Request) {
	var req credentialsRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	// A guest signing up is claiming the account they are already using.
	user, token, err := s.auth.Register(r.Context(), strings.TrimSpace(req.Username), req.Password, s.currentUser(r))
	if err != nil {
		writeAuthError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, authResponse{
		Token: token,
		User:  userResponse{ID: user.ID.String(), Username: user.Username},
	})
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	var req credentialsRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	// A guest signing in brings what they made as a guest with them.
	user, token, err := s.auth.Login(r.Context(), strings.TrimSpace(req.Username), req.Password, s.currentUser(r))
	if err != nil {
		writeAuthError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, authResponse{
		Token: token,
		User:  userResponse{ID: user.ID.String(), Username: user.Username},
	})
}

// handleGuest gives a visitor an account of their own to keep things in: a
// name other people see, a session, and nothing to sign in with until they
// claim it by registering. A caller who is already somebody gets themselves.
func (s *Server) handleGuest(w http.ResponseWriter, r *http.Request) {
	var req guestRequest
	if r.ContentLength != 0 && !decodeJSON(w, r, &req) {
		return
	}
	if user := s.currentUser(r); user != nil {
		writeJSON(w, http.StatusOK, authResponse{
			Token: bearerToken(r),
			User:  userResponse{ID: user.ID.String(), Username: user.Username, Guest: user.Guest},
		})
		return
	}
	user, token, err := s.auth.Guest(r.Context(), req.Name)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, authResponse{
		Token: token,
		User:  userResponse{ID: user.ID.String(), Username: user.Username, Guest: true},
	})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireUser(w, r); !ok {
		return
	}
	if err := s.auth.Logout(r.Context(), bearerToken(r)); err != nil && !errors.Is(err, auth.ErrInvalidToken) {
		writeStoreError(w, err, "session not found")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleMe describes the caller: their identity and what the server allows.
func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	body := map[string]any{
		"requireLogin":     s.auth.RequireLogin(),
		"registrationOpen": s.auth.RegistrationOpen(),
		// Whether a visitor may be given a guest account (POST /auth/guest).
		"guestAccounts": s.auth.GuestsAllowed(),
	}
	if user := s.currentUser(r); user != nil {
		body["authenticated"] = true
		body["user"] = userResponse{ID: user.ID.String(), Username: user.Username, Guest: user.Guest}
		// A guest account: signed in as far as every endpoint is concerned, and
		// still somebody who has not signed up.
		body["guest"] = user.Guest
		// The account tab reads these flat, beside the policy flags.
		body["username"] = user.Username
		body["displayName"] = user.DisplayName
		body["iconUrl"] = user.IconURL
		body["iconVersion"] = user.IconVersion
		// Empty when the account never chose; the client's own default applies.
		body["searchPlatforms"] = nonNilStrings(user.SearchPlatforms)
	} else {
		body["authenticated"] = false
		body["guest"] = true
	}
	writeJSON(w, http.StatusOK, body)
}

func writeAuthError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, auth.ErrRegistrationClosed), errors.Is(err, auth.ErrGuestsClosed):
		writeError(w, http.StatusForbidden, err.Error())
	case errors.Is(err, auth.ErrUsernameTaken):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, auth.ErrInvalidCredentials):
		writeError(w, http.StatusUnauthorized, err.Error())
	case errors.Is(err, auth.ErrInvalidInput):
		writeError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, auth.ErrInvalidToken):
		writeError(w, http.StatusUnauthorized, err.Error())
	default:
		writeError(w, http.StatusInternalServerError, err.Error())
	}
}

// decodeJSON reads a bounded JSON body into v.
func decodeJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	body := http.MaxBytesReader(w, r.Body, 1<<20)
	if err := json.NewDecoder(body).Decode(v); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return false
	}
	return true
}

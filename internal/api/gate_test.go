package api

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kyleraykbs/MusOak/internal/config"
)

// A server with a password asks for it before anything else; asking whether
// there is one, and checking one, are open.
func TestTheServerPasswordGatesEverything(t *testing.T) {
	c := newHTTPTestServer(t, func(cfg *config.Config) {
		cfg.ServerPassword = "open-sesame"
		cfg.RateLimit.LoginPerMinute = 0
	})
	do := func(method, path, password string, body any) int {
		t.Helper()
		req := map[string]string{}
		if password != "" {
			req["X-MusOak-Password"] = password
		}
		return c.doHeaders(method, path, req, body).Code
	}
	if got := do(http.MethodGet, "/api/v1/providers", "", nil); got != http.StatusUnauthorized {
		t.Fatalf("a request without the password = %d, want 401", got)
	}
	if got := do(http.MethodGet, "/api/v1/providers", "wrong", nil); got != http.StatusUnauthorized {
		t.Fatalf("a request with the wrong password = %d, want 401", got)
	}
	if got := do(http.MethodGet, "/api/v1/providers", "open-sesame", nil); got != http.StatusOK {
		t.Fatalf("a request with the password = %d, want 200", got)
	}
	rec := c.doHeaders(http.MethodGet, "/api/v1/gate", nil, nil)
	var answer struct {
		Required bool `json:"required"`
	}
	c.decode(rec, &answer)
	if rec.Code != http.StatusOK || !answer.Required {
		t.Fatalf("asking = %d %+v, want it to say a password is asked", rec.Code, answer)
	}
	if got := do(http.MethodPost, "/api/v1/gate", "", map[string]string{"password": "nope"}); got != http.StatusUnauthorized {
		t.Fatalf("checking a wrong password = %d, want 401", got)
	}
	if got := do(http.MethodPost, "/api/v1/gate", "", map[string]string{"password": "open-sesame"}); got != http.StatusNoContent {
		t.Fatalf("checking the password = %d, want 204", got)
	}
	if got := do(http.MethodGet, "/healthz", "", nil); got != http.StatusOK {
		t.Fatalf("health = %d, want it open", got)
	}

	// A server without one asks nothing.
	open := newHTTPTestServer(t, nil)
	rec = open.doHeaders(http.MethodGet, "/api/v1/gate", nil, nil)
	open.decode(rec, &answer)
	if answer.Required {
		t.Fatal("a server with no password says it asks for one")
	}
	if got := open.doHeaders(http.MethodGet, "/api/v1/providers", nil, nil).Code; got != http.StatusOK {
		t.Fatalf("a server with no password refused a request: %d", got)
	}
}

// Whoever is signed in stays in when the password is turned on: a live session
// passes without it, and is not asked for it. A dead token is no session.
func TestASignedInSessionNeedsNoServerPassword(t *testing.T) {
	c := newHTTPTestServer(t, func(cfg *config.Config) {
		cfg.RateLimit.LoginPerMinute = 0
		cfg.RequireLogin = true
	})
	token := c.register("kyle", "hunter2hunter2")
	// The password goes on after the session was made.
	c.Server.cfg.ServerPassword = "open-sesame"

	if got := c.do(http.MethodGet, "/api/v1/me", token, nil).Code; got != http.StatusOK {
		t.Fatalf("a signed-in request without the password = %d, want 200", got)
	}
	rec := c.do(http.MethodGet, "/api/v1/gate", token, nil)
	var answer struct {
		Required bool `json:"required"`
	}
	c.decode(rec, &answer)
	if answer.Required {
		t.Fatal("a signed-in caller is told the server asks for its password")
	}

	rec = c.do(http.MethodGet, "/api/v1/providers", "not-a-token", nil)
	var refusal struct {
		ServerPasswordRequired bool `json:"serverPasswordRequired"`
	}
	c.decode(rec, &refusal)
	// requireLogin is on as well: a stranger is asked for the server's password
	// first, which is the question the web app knows how to put.
	if rec.Code != http.StatusUnauthorized || !refusal.ServerPasswordRequired {
		t.Fatalf("a dead token = %d %s, want the server password asked", rec.Code, rec.Body.String())
	}
	if got := c.doHeaders(http.MethodPost, "/api/v1/auth/register", nil,
		map[string]string{"username": "sam", "password": "hunter2hunter2"}).Code; got != http.StatusUnauthorized {
		t.Fatalf("signing up without the password = %d, want 401", got)
	}
}

// Somebody with an account is never asked for the server password again on a
// device they were in on: their session hands the device a pass, which works
// after the session is gone and after the password changes. And they can sign
// in without the password on a device they never used.
func TestAnAccountIsNeverAskedForTheServerPasswordAgain(t *testing.T) {
	c := newHTTPTestServer(t, func(cfg *config.Config) {
		cfg.RateLimit.LoginPerMinute = 0
	})
	token := c.register("lain", "hunter2hunter2")
	c.Server.cfg.ServerPassword = "open-sesame"

	var answer struct {
		Required bool   `json:"required"`
		Pass     string `json:"pass"`
	}
	c.decode(c.do(http.MethodGet, "/api/v1/gate", token, nil), &answer)
	if answer.Required || !strings.HasPrefix(answer.Pass, "mgp_") {
		t.Fatalf("a signed-in device's gate answer = %+v, want a pass", answer)
	}
	pass := answer.Pass

	// Signed out (or the session long expired): the pass is enough.
	if got := c.do(http.MethodPost, "/api/v1/auth/logout", token, nil).Code; got >= 300 {
		t.Fatalf("logout = %d", got)
	}
	withPass := map[string]string{"X-MusOak-Password": pass}
	if got := c.doHeaders(http.MethodGet, "/api/v1/providers", withPass, nil).Code; got != http.StatusOK {
		t.Fatalf("a request with the pass and no session = %d, want 200", got)
	}
	var again struct {
		Required bool   `json:"required"`
		Pass     string `json:"pass"`
	}
	c.decode(c.doHeaders(http.MethodGet, "/api/v1/gate", withPass, nil), &again)
	if again.Required || again.Pass != "" {
		t.Fatalf("the gate answer for a device with a pass = %+v, want nothing asked or given", again)
	}

	// A new password does not shut the device out.
	c.Server.cfg.ServerPassword = "new-sesame"
	if got := c.doHeaders(http.MethodGet, "/api/v1/providers", withPass, nil).Code; got != http.StatusOK {
		t.Fatalf("the pass after a password change = %d, want 200", got)
	}

	// A made-up pass is nobody's.
	bogus := map[string]string{"X-MusOak-Password": "mgp_made-up"}
	if got := c.doHeaders(http.MethodGet, "/api/v1/providers", bogus, nil).Code; got != http.StatusUnauthorized {
		t.Fatalf("a made-up pass = %d, want 401", got)
	}

	// A device never used before: signing in needs no server password.
	rec := c.doHeaders(http.MethodPost, "/api/v1/auth/login", nil,
		map[string]string{"username": "lain", "password": "hunter2hunter2"})
	if rec.Code != http.StatusOK {
		t.Fatalf("signing in without the server password = %d %s, want 200", rec.Code, rec.Body.String())
	}
	// Signing up still needs it.
	if got := c.doHeaders(http.MethodPost, "/api/v1/auth/register", nil,
		map[string]string{"username": "stranger", "password": "hunter2hunter2"}).Code; got != http.StatusUnauthorized {
		t.Fatalf("signing up without the password = %d, want 401", got)
	}
}

// doHeaders is do with headers of the caller's choosing and no token.
func (c *testClient) doHeaders(method, path string, headers map[string]string, body any) *httptest.ResponseRecorder {
	c.t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			c.t.Fatal(err)
		}
		reader = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, reader)
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	c.Server.Handler().ServeHTTP(rec, req)
	return rec
}

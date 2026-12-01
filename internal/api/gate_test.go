package api

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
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

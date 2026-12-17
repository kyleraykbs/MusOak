package api

import (
	"net/http"
	"testing"
)

// An account keeps its preferences on the server, so every device it signs in
// on reads the same; one account's are not another's.
func TestPreferencesFollowTheAccount(t *testing.T) {
	c := newHTTPTestServer(t, nil)
	kyle := c.register("kyle", "hunter2hunter2")
	sam := c.register("sam", "hunter2hunter2")

	radio := map[string]any{"shares": map[string]int{"deezer": 60, "listenbrainz": 40, "ytmusic": 15}}
	if got := c.do(http.MethodPut, "/api/v1/me/prefs/radio", kyle, radio).Code; got != http.StatusNoContent {
		t.Fatalf("keeping a preference = %d", got)
	}
	var answer struct {
		Prefs map[string]struct {
			Shares map[string]int `json:"shares"`
		} `json:"prefs"`
	}
	c.decode(c.do(http.MethodGet, "/api/v1/me/prefs", kyle, nil), &answer)
	if answer.Prefs["radio"].Shares["deezer"] != 60 {
		t.Fatalf("prefs = %+v", answer.Prefs)
	}
	var theirs struct {
		Prefs map[string]any `json:"prefs"`
	}
	c.decode(c.do(http.MethodGet, "/api/v1/me/prefs", sam, nil), &theirs)
	if len(theirs.Prefs) != 0 {
		t.Fatalf("another account's preferences = %+v", theirs.Prefs)
	}
	if got := c.do(http.MethodPut, "/api/v1/me/prefs/no%20spaces", kyle, radio).Code; got != http.StatusBadRequest {
		t.Fatalf("a bad key = %d, want 400", got)
	}
	if got := c.do(http.MethodGet, "/api/v1/me/prefs", "", nil).Code; got != http.StatusUnauthorized {
		t.Fatalf("no account = %d, want 401", got)
	}
}

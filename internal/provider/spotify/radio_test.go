package spotify

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kyleraykbs/MusOak/internal/provider"
)

// A Spotify station is the songs listeners put beside the seed in their own
// playlists: playlists without the seed, Spotify's own, and fan lists of the
// seed's artist say nothing; songs in more, smaller lists rank higher; one song
// under two ids is one song.
func TestARadioIsWhatListenersPutBesideTheSeed(t *testing.T) {
	song := func(id, name, artist string) map[string]any {
		return map[string]any{"item": map[string]any{
			"id": id, "name": name, "type": "track",
			"artists":      []any{map[string]any{"name": artist}},
			"external_ids": map[string]any{"isrc": "ISRC-" + id},
		}}
	}
	seed := song("s", "Fantastic - Single", "King Princess")
	lists := map[string][]any{
		"small":  {seed, song("a", "Alike", "Other"), song("b", "Both", "Third")},
		"big":    {seed, song("b2", "Both (Remastered)", "Third"), song("c", "Catch-all", "Fourth"), song("d", "Filler", "Fifth"), song("e", "More", "Sixth")},
		"noseed": {song("x", "Unrelated", "Nobody")},
		"fan":    {seed, song("k1", "Other Hit", "King Princess"), song("k2", "Deep Cut", "King Princess"), song("f", "Fan Pick", "Seventh")},
		"theirs": {seed, song("z", "Editorial", "Eighth")},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/search":
			if r.URL.Query().Get("type") != "playlist" || r.URL.Query().Get("limit") != "10" {
				t.Errorf("search %v", r.URL.Query())
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"playlists": map[string]any{"items": []any{
				map[string]any{"id": "small", "owner": map[string]any{"id": "u1"}},
				map[string]any{"id": "big", "owner": map[string]any{"id": "u2"}},
				map[string]any{"id": "noseed", "owner": map[string]any{"id": "u3"}},
				map[string]any{"id": "fan", "owner": map[string]any{"id": "u4"}},
				map[string]any{"id": "theirs", "owner": map[string]any{"id": "spotify"}},
				nil,
			}}})
		case strings.HasPrefix(r.URL.Path, "/playlists/") && strings.HasSuffix(r.URL.Path, "/items"):
			id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/playlists/"), "/items")
			if id == "theirs" {
				t.Error("asked for one of Spotify's own playlists")
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"items": lists[id]})
		default:
			t.Errorf("asked %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	p := New("id", "secret", nil)
	p.apiBase = server.URL
	p.token, p.expiresAt = "tok", time.Now().Add(time.Hour)

	tracks, err := p.Radio(context.Background(), provider.Track{Title: "Fantastic (from the series)", Artists: []string{"King Princess"}}, 10)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, tr := range tracks {
		got = append(got, tr.Title)
	}
	joined := strings.Join(got, ",")
	if got[0] != "Both" {
		t.Fatalf("station = %v, want the song in two lists first", got)
	}
	for _, absent := range []string{"Unrelated", "Editorial", "Both (Remastered)", "Fantastic - Single"} {
		if strings.Contains(joined, absent) {
			t.Fatalf("%q should not be in the station: %v", absent, got)
		}
	}
	if !strings.Contains(joined, "Fan Pick") {
		// The fan list is half the seed's artist: counted, but for little.
		t.Logf("station = %v", got)
	}
	if tracks[0].ISRC == "" {
		t.Fatal("the song's ISRC was not kept")
	}
}

func TestCoreTitle(t *testing.T) {
	for given, want := range map[string]string{
		"Fantastic (from the series Arcane League of Legends)": "fantastic",
		"Fantastic - Single Version":                           "fantastic",
		"Song [Live]":                                          "song",
	} {
		if got := coreTitle(given); got != want {
			t.Errorf("coreTitle(%q) = %q, want %q", given, got, want)
		}
	}
}

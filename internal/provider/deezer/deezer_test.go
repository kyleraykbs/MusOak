package deezer

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kyleraykbs/MusOak/internal/provider"
)

// The seed is found by its ISRC, and the station is its artist's radio
// without the seed itself.
func TestARadioIsTheSeedsArtistsRadio(t *testing.T) {
	var asked []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.Path)
		switch {
		case r.URL.Path == "/track/isrc:GBAYE0601498":
			_, _ = w.Write([]byte(`{"id": 7, "title": "Seed", "artist": {"id": 42, "name": "Band"}}`))
		case r.URL.Path == "/artist/42/radio":
			_, _ = w.Write([]byte(`{"data": [
				{"id": 7, "title": "Seed", "duration": 200, "artist": {"name": "Band"}},
				{"id": 8, "title": "Next", "duration": 180, "isrc": "X1", "artist": {"name": "Other"}, "album": {"title": "LP", "cover_xl": "https://img/x.jpg"}}
			]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	tracks, err := NewAt(server.URL, nil).Radio(context.Background(),
		provider.Track{Title: "Seed", Artists: []string{"Band"}, ISRC: "GBAYE0601498"}, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(tracks) != 1 || tracks[0].Title != "Next" || tracks[0].ProviderTrackID != "8" {
		t.Fatalf("tracks = %+v, want the radio without the seed", tracks)
	}
	if tracks[0].DurationMs != 180_000 || tracks[0].Artists[0] != "Other" || tracks[0].ArtworkURL == "" {
		t.Fatalf("track = %+v", tracks[0])
	}
}

// Without an ISRC the seed is searched for by artist and title; Deezer's error
// objects (sent with a 200) are failures, not empty answers.
func TestASeedWithoutAnISRCIsSearchedFor(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/search":
			if !strings.Contains(r.URL.Query().Get("q"), `artist:"Band"`) {
				t.Errorf("search q = %q", r.URL.Query().Get("q"))
			}
			_, _ = w.Write([]byte(`{"data": [{"id": 3, "artist": {"id": 9}}]}`))
		case "/artist/9/radio":
			_, _ = w.Write([]byte(`{"error": {"type": "DataException", "message": "no data", "code": 800}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	_, err := NewAt(server.URL, nil).Radio(context.Background(), provider.Track{Title: "Seed", Artists: []string{"Band"}}, 10)
	if err == nil || !strings.Contains(err.Error(), "no data") {
		t.Fatalf("err = %v, want Deezer's own error", err)
	}
}

// A station longer than one answer asks again and keeps only the new songs.
func TestALongerStationAsksAgain(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/track/isrc:X":
			_, _ = w.Write([]byte(`{"id": 1, "artist": {"id": 5}}`))
		case "/artist/5/radio":
			calls++
			if calls == 1 {
				_, _ = w.Write([]byte(`{"data": [{"id": 2, "title": "A", "artist": {"name": "x"}}, {"id": 3, "title": "B", "artist": {"name": "x"}}]}`))
			} else {
				_, _ = w.Write([]byte(`{"data": [{"id": 3, "title": "B", "artist": {"name": "x"}}, {"id": 4, "title": "C", "artist": {"name": "x"}}]}`))
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	p := NewAt(server.URL, nil)
	tracks, err := p.Radio(context.Background(), provider.Track{Title: "Seed", ISRC: "X"}, 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(tracks) != 3 || calls != 2 {
		t.Fatalf("tracks = %d after %d calls, want 3 from 2 (the repeat thrown out)", len(tracks), calls)
	}
}

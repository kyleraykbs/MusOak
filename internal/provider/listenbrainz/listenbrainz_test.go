package listenbrainz

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kyleraykbs/MusOak/internal/provider"
)

// A station is the seed's artist and the artists most like it, a few of each
// one's most played songs, without the seed; the token goes to ListenBrainz's
// API and not to its labs.
func TestARadioIsTheSeedsArtistAndItsNeighbours(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Token secret" {
			t.Errorf("api Authorization = %q", got)
		}
		switch {
		case r.URL.Path == "/1/metadata/lookup/":
			if r.URL.Query().Get("artist_name") != "Band" || r.URL.Query().Get("recording_name") != "Seed" {
				t.Errorf("lookup query = %v", r.URL.Query())
			}
			_, _ = w.Write([]byte(`{"artist_mbids": ["a-band"], "recording_mbid": "r-seed"}`))
		case r.URL.Path == "/1/popularity/top-recordings-for-artist/a-band":
			_, _ = w.Write([]byte(`[
				{"recording_mbid": "r-seed", "recording_name": "Seed", "artist_name": "Band", "length": 200000},
				{"recording_mbid": "r-hit", "recording_name": "Hit", "artist_name": "Band", "length": 190000, "caa_release_mbid": "rel", "caa_id": 5}
			]`))
		case r.URL.Path == "/1/popularity/top-recordings-for-artist/a-near":
			_, _ = w.Write([]byte(`[{"recording_mbid": "r-near", "recording_name": "Near", "artist_name": "Neighbour", "length": 210000}]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer api.Close()
	labs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Error("the token was sent to the labs API")
		}
		if r.URL.Path != "/similar-artists/json" || r.URL.Query().Get("artist_mbids") != "a-band" {
			t.Errorf("labs asked %s?%s", r.URL.Path, r.URL.RawQuery)
		}
		_, _ = w.Write([]byte(`[{"artist_mbid": "a-near", "name": "Neighbour"}]`))
	}))
	defer labs.Close()

	p := NewAt(api.URL, labs.URL, "secret", nil)
	p.shuffle = func(int, func(i, j int)) {} // keep each artist's order
	tracks, err := p.Radio(context.Background(), provider.Track{Title: "Seed", Artists: []string{"Band"}}, 10)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, track := range tracks {
		got = append(got, track.Title)
	}
	if strings.Join(got, ",") != "Hit,Near" {
		t.Fatalf("station = %v, want the seed's artist's hit and its neighbour's, without the seed", got)
	}
	if tracks[0].ArtworkURL != "https://coverartarchive.org/release/rel/5-500.jpg" || tracks[0].DurationMs != 190000 {
		t.Fatalf("track = %+v", tracks[0])
	}
}

// The browser check ListenBrainz puts in front of anonymous callers is said
// for what it is.
func TestTheBrowserCheckIsNamed(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("<!DOCTYPE html><title>Verifying your browser</title>"))
	}))
	defer api.Close()
	_, err := NewAt(api.URL, api.URL, "", nil).Radio(context.Background(), provider.Track{Title: "Seed", Artists: []string{"Band"}}, 10)
	if err == nil || !strings.Contains(err.Error(), "browser check") {
		t.Fatalf("err = %v", err)
	}
}

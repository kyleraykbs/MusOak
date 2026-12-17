package listenbrainz

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kyleraykbs/MusOak/internal/provider"
)

// A song ListenBrainz knows too little about falls back to the seed's artist
// and the artists most like it, a few of each one's most played songs, without
// the seed; the token goes to ListenBrainz's API and not to its labs.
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
		switch r.URL.Path {
		case "/similar-recordings/json":
			_, _ = w.Write([]byte(`[]`)) // nothing known about the song
		case "/similar-artists/json":
			if r.URL.Query().Get("artist_mbids") != "a-band" {
				t.Errorf("labs asked %s?%s", r.URL.Path, r.URL.RawQuery)
			}
			_, _ = w.Write([]byte(`[{"artist_mbid": "a-near", "name": "Neighbour"}]`))
		default:
			t.Errorf("labs asked %s", r.URL.Path)
		}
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

// A song ListenBrainz knows is a song radio: the recordings played alongside
// it, most similar first, and nothing from the artist fallback.
func TestARadioIsTheRecordingsPlayedAlongsideTheSeed(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/1/metadata/lookup/" {
			t.Errorf("api asked %s: the song radio needs only the lookup", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"artist_mbids": ["a-band"], "recording_mbid": "r-seed"}`))
	}))
	defer api.Close()
	labs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/similar-recordings/json" || r.URL.Query().Get("recording_mbids") != "r-seed" ||
			r.URL.Query().Get("algorithm") == "" {
			t.Errorf("labs asked %s?%s", r.URL.Path, r.URL.RawQuery)
		}
		_, _ = w.Write([]byte(`[
			{"recording_mbid": "r-1", "recording_name": "Song 2", "artist_credit_name": "Blur", "release_name": "Blur", "caa_release_mbid": "rel", "caa_id": 9, "score": 1878},
			{"recording_mbid": "r-seed", "recording_name": "Seed", "artist_credit_name": "Band"},
			{"recording_mbid": "r-2", "recording_name": "Lithium", "artist_credit_name": "Nirvana"}
		]`))
	}))
	defer labs.Close()

	tracks, err := NewAt(api.URL, labs.URL, "", nil).Radio(context.Background(), provider.Track{Title: "Seed", Artists: []string{"Band"}}, 4)
	if err != nil {
		t.Fatal(err)
	}
	if len(tracks) != 2 || tracks[0].Title != "Song 2" || tracks[0].Artists[0] != "Blur" || tracks[1].Title != "Lithium" {
		t.Fatalf("station = %+v, want the similar recordings without the seed", tracks)
	}
	if tracks[0].ArtworkURL != "https://coverartarchive.org/release/rel/9-500.jpg" {
		t.Fatalf("artwork = %q", tracks[0].ArtworkURL)
	}
}

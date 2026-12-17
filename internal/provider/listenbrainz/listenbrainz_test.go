package listenbrainz

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kyleraykbs/MusOak/internal/provider"
)

// fakeLabs answers the labs endpoints from a table of paths; a path not in it
// is a test failure.
func fakeLabs(t *testing.T, answer func(r *http.Request) (string, bool)) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Error("the token was sent to the labs API")
		}
		body, ok := answer(r)
		if !ok {
			t.Errorf("labs asked %s?%s", r.URL.Path, r.URL.RawQuery)
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	return server
}

// A song ListenBrainz knows is a song radio: found through the labs lookup,
// the recordings played alongside it, most similar first, and the API is not
// needed at all.
func TestARadioIsTheRecordingsPlayedAlongsideTheSeed(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("api asked %s: the song radio needs only the labs", r.URL.Path)
	}))
	defer api.Close()
	labs := fakeLabs(t, func(r *http.Request) (string, bool) {
		switch r.URL.Path {
		case "/acr-lookup/json":
			if r.URL.Query().Get("artist_credit_name") != "Band" {
				return "", false
			}
			if r.URL.Query().Get("recording_name") != "Seed" {
				return `[]`, true // the title with its extras is not found
			}
			return `[{"artist_mbids": ["a-band"], "recording_mbid": "r-seed"}]`, true
		case "/similar-recordings/json":
			if r.URL.Query().Get("recording_mbids") != "r-seed" || r.URL.Query().Get("algorithm") == "" {
				return "", false
			}
			return `[
				{"recording_mbid": "r-1", "recording_name": "Song 2", "artist_credit_name": "Blur", "release_name": "Blur", "caa_release_mbid": "rel", "caa_id": 9, "score": 1878},
				{"recording_mbid": "r-seed", "recording_name": "Seed", "artist_credit_name": "Band"},
				{"recording_mbid": "r-2", "recording_name": "Lithium", "artist_credit_name": "Nirvana"}
			]`, true
		}
		return "", false
	})

	tracks, err := NewAt(api.URL, labs.URL, "", nil).Radio(context.Background(),
		provider.Track{Title: "Seed (from the series Something)", Artists: []string{"Band"}}, 4)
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

// A song MusicBrainz does not know ("mud" by DWLLRS) has an artist it may: found
// through another of the artist's songs, and the station is the artist's mix -
// the artist and those like it, a few of each one's most played songs. The
// token goes to the API (for the popularity data) and not to the labs.
func TestASongNobodyKnowsIsTheArtistsMix(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Token secret" {
			t.Errorf("api Authorization = %q", got)
		}
		switch r.URL.Path {
		case "/1/popularity/top-recordings-for-artist/a-band":
			_, _ = w.Write([]byte(`[{"recording_mbid": "r-hit", "recording_name": "Hit", "artist_name": "Band", "length": 190000}]`))
		case "/1/popularity/top-recordings-for-artist/a-near":
			_, _ = w.Write([]byte(`[{"recording_mbid": "r-near", "recording_name": "Near", "artist_name": "Neighbour", "length": 210000}]`))
		default:
			t.Errorf("api asked %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer api.Close()
	labs := fakeLabs(t, func(r *http.Request) (string, bool) {
		q := r.URL.Query()
		switch r.URL.Path {
		case "/acr-lookup/json":
			if q.Get("recording_name") == "Hit" {
				return `[{"artist_mbids": ["a-band"], "recording_mbid": "r-hit"}]`, true
			}
			return `[]`, true // the seed itself is unknown
		case "/recording-search/json":
			return `[{"recording_name": "Hit", "artist_credit_name": "Someone Else"}, {"recording_name": "Hit", "artist_credit_name": "band"}]`, true
		case "/similar-artists/json":
			if q.Get("artist_mbids") != "a-band" {
				return "", false
			}
			return `[{"artist_mbid": "a-near", "name": "Neighbour"}]`, true
		}
		return "", false
	})

	p := NewAt(api.URL, labs.URL, "secret", nil)
	p.shuffle = func(int, func(i, j int)) {}
	tracks, err := p.Radio(context.Background(), provider.Track{Title: "mud", Artists: []string{"Band"}}, 10)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, track := range tracks {
		got = append(got, track.Title)
	}
	if strings.Join(got, ",") != "Hit,Near" {
		t.Fatalf("station = %v, want the artist's hit and its neighbour's", got)
	}
}

// The browser check ListenBrainz puts in front of callers it does not know is
// said for what it is.
func TestTheBrowserCheckIsNamed(t *testing.T) {
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("<!DOCTYPE html><title>Verifying your browser</title>"))
	}))
	defer page.Close()
	_, err := NewAt(page.URL, page.URL, "", nil).Radio(context.Background(), provider.Track{Title: "Seed", Artists: []string{"Band"}}, 10)
	if err == nil || !strings.Contains(err.Error(), "browser check") {
		t.Fatalf("err = %v", err)
	}
}

// A station from the artist's mix says so, for the listener to be told.
func TestAnArtistMixSaysSo(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`[{"recording_mbid": "r-hit", "recording_name": "Hit", "artist_name": "Band"}]`))
	}))
	defer api.Close()
	labs := fakeLabs(t, func(r *http.Request) (string, bool) {
		switch r.URL.Path {
		case "/acr-lookup/json":
			if r.URL.Query().Get("recording_name") == "Hit" {
				return `[{"artist_mbids": ["a-band"], "recording_mbid": "r-hit"}]`, true
			}
			return `[]`, true
		case "/recording-search/json":
			return `[{"recording_name": "Hit", "artist_credit_name": "Band"}]`, true
		case "/similar-artists/json":
			return `[]`, true
		}
		return "", false
	})
	_, note, err := NewAt(api.URL, labs.URL, "", nil).RadioWithNote(context.Background(), provider.Track{Title: "mud", Artists: []string{"Band"}}, 10)
	if err != nil {
		t.Fatal(err)
	}
	if note == nil || note.Kind != "artist" || !strings.Contains(note.Message, "mud") {
		t.Fatalf("note = %+v", note)
	}
}

func TestTitlesLoseTheirExtras(t *testing.T) {
	for given, want := range map[string]string{
		"Fantastic (from the series Arcane League of Legends)": "Fantastic",
		"Song [Official Video]":                                "Song",
		"Song - Remastered 2011":                               "Song",
		"Song (feat. Someone) [Live]":                          "Song",
		"Plain":                                                "Plain",
	} {
		if got := plainTitle(given); got != want {
			t.Errorf("plainTitle(%q) = %q, want %q", given, got, want)
		}
	}
}

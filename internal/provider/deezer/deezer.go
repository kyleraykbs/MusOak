// Package deezer suggests songs for a radio from Deezer's public API.
//
// It is a radio source and nothing else: it never searches and never
// downloads. Deezer's artist radio is open - no account, no key - and every
// track it names is matched to a playable source like any other suggestion.
// The seed is found on Deezer by its ISRC when it has one, and by artist and
// title otherwise; the station is that artist's radio.
package deezer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/kyleraykbs/MusOak/internal/provider"
)

// Name is the provider's registry name.
const Name = "deezer"

const defaultBase = "https://api.deezer.com"

// radioCalls is how many times a station is asked of Deezer's radio at most.
const radioCalls = 3

// Provider is the Deezer radio source.
type Provider struct {
	base   string
	http   *http.Client
	logger *slog.Logger
}

// New builds the provider against Deezer's own API.
func New(logger *slog.Logger) *Provider {
	return NewAt(defaultBase, logger)
}

// NewAt builds the provider against another base URL; tests use it.
func NewAt(base string, logger *slog.Logger) *Provider {
	if logger == nil {
		logger = slog.Default()
	}
	return &Provider{
		base:   strings.TrimRight(base, "/"),
		http:   &http.Client{Timeout: 15 * time.Second},
		logger: logger,
	}
}

// Name implements provider.Provider.
func (p *Provider) Name() string { return Name }

// Capabilities implements provider.Provider: a radio, from the seed's metadata.
func (p *Provider) Capabilities() provider.Caps {
	return provider.Caps{Radio: true, RadioFromMetadata: true, RadioFromArtist: true}
}

// Search implements provider.Provider; Deezer is not searched here.
func (p *Provider) Search(context.Context, string, provider.SearchOpts) ([]provider.Track, error) {
	return nil, errors.New("deezer: search is not offered")
}

// Download implements provider.Provider; Deezer's audio is not fetched.
func (p *Provider) Download(context.Context, string, string, provider.ProgressFunc) error {
	return errors.New("deezer: downloads are not offered")
}

type deezerTrack struct {
	ID       int64  `json:"id"`
	Title    string `json:"title"`
	Duration int64  `json:"duration"`
	ISRC     string `json:"isrc"`
	Artist   struct {
		ID   int64  `json:"id"`
		Name string `json:"name"`
	} `json:"artist"`
	Album struct {
		Title   string `json:"title"`
		CoverXL string `json:"cover_xl"`
	} `json:"album"`
}

type deezerError struct {
	Error *struct {
		Type    string `json:"type"`
		Message string `json:"message"`
		Code    int    `json:"code"`
	} `json:"error"`
}

// Radio implements provider.RadioProvider: the seed's artist's radio on
// Deezer, without the seed itself.
func (p *Provider) Radio(ctx context.Context, seed provider.Track, limit int) ([]provider.Track, error) {
	if limit <= 0 {
		limit = 25
	}
	if limit > radioCalls*100 {
		limit = radioCalls * 100
	}
	artistID, seedID, err := p.findArtist(ctx, seed)
	if err != nil {
		return nil, err
	}
	// The radio answers at most 100 songs, a different 100 each time it is
	// asked: a longer station is asked for again, up to a few times, with the
	// songs it already gave thrown out.
	perCall := min(limit, 100)
	seen := map[int64]bool{seedID: true}
	var out []provider.Track
	for call := 0; call < radioCalls && len(out) < limit; call++ {
		var page struct {
			deezerError
			Data []deezerTrack `json:"data"`
		}
		if err := p.get(ctx, "/artist/"+strconv.FormatInt(artistID, 10)+"/radio?limit="+strconv.Itoa(perCall), &page); err != nil {
			if len(out) > 0 {
				break
			}
			return nil, err
		}
		fresh := 0
		for _, item := range page.Data {
			if item.ID == 0 || seen[item.ID] || item.Title == "" || len(out) >= limit {
				continue
			}
			seen[item.ID] = true
			out = append(out, toTrack(item))
			fresh++
		}
		if fresh == 0 {
			break // it has nothing more to give
		}
	}
	return out, nil
}

// findArtist finds the seed's artist on Deezer: through the recording when
// its ISRC is known, and by artist and title otherwise, and by the artist's
// name alone when Deezer has the artist but not the song.
func (p *Provider) findArtist(ctx context.Context, seed provider.Track) (artistID, trackID int64, err error) {
	if isrc := strings.TrimSpace(seed.ISRC); isrc != "" {
		var track struct {
			deezerError
			deezerTrack
		}
		if err := p.get(ctx, "/track/isrc:"+url.PathEscape(isrc), &track); err == nil && track.Artist.ID != 0 {
			return track.Artist.ID, track.ID, nil
		}
	}
	artist := ""
	if len(seed.Artists) > 0 {
		artist = seed.Artists[0]
	}
	if artist == "" && seed.Title == "" {
		return 0, 0, errors.New("deezer radio: the seed has no title or artist")
	}
	query := url.Values{}
	query.Set("q", fmt.Sprintf("artist:%q track:%q", artist, seed.Title))
	query.Set("limit", "5")
	var found struct {
		deezerError
		Data []deezerTrack `json:"data"`
	}
	if err := p.get(ctx, "/search?"+query.Encode(), &found); err == nil {
		for _, hit := range found.Data {
			if hit.Artist.ID != 0 {
				return hit.Artist.ID, hit.ID, nil
			}
		}
	}
	if artist != "" {
		query = url.Values{}
		query.Set("q", artist)
		query.Set("limit", "1")
		var artists struct {
			deezerError
			Data []struct {
				ID int64 `json:"id"`
			} `json:"data"`
		}
		if err := p.get(ctx, "/search/artist?"+query.Encode(), &artists); err == nil && len(artists.Data) > 0 {
			return artists.Data[0].ID, 0, nil
		}
	}
	return 0, 0, fmt.Errorf("deezer radio: %q by %q is not on Deezer", seed.Title, artist)
}

func toTrack(item deezerTrack) provider.Track {
	track := provider.Track{
		ProviderTrackID: strconv.FormatInt(item.ID, 10),
		Title:           item.Title,
		Album:           item.Album.Title,
		DurationMs:      item.Duration * 1000,
		ISRC:            item.ISRC,
		ArtworkURL:      item.Album.CoverXL,
	}
	if item.Artist.Name != "" {
		track.Artists = []string{item.Artist.Name}
	}
	return track
}

// get reads one API answer into out. Deezer reports most failures as a 200
// whose body is an error object, so that is checked as well as the status.
func (p *Provider) get(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.base+path, nil)
	if err != nil {
		return err
	}
	resp, err := p.http.Do(req)
	if err != nil {
		return fmt.Errorf("deezer: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return fmt.Errorf("deezer: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("deezer: %s answered %d", path, resp.StatusCode)
	}
	var failure deezerError
	if json.Unmarshal(raw, &failure) == nil && failure.Error != nil {
		return fmt.Errorf("deezer: %s", failure.Error.Message)
	}
	return json.Unmarshal(raw, out)
}

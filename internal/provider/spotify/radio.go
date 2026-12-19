package spotify

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/kyleraykbs/MusOak/internal/provider"
)

// A Spotify station, grown from the playlists Spotify's listeners make.
//
// Spotify closed every ready-made way to a station to apps made after 2024 -
// recommendations, related artists, an artist's top tracks all answer 404 or
// 403 - but searching playlists and reading their songs are open. So the
// station is built the way people built them before those existed: find
// playlists with the seed song in them ("songs like fantastic by king
// princess" is a real one), and the songs that turn up beside it most often,
// in the most focused lists, are the station. Tried on "Fantastic" by King
// Princess it gave The Weeknd, Lana Del Rey, Stromae from the same
// soundtrack, The Marías, Chappell Roan.

const (
	// radioSearchPages is how many pages (of searchCap) each playlist search
	// reads.
	radioSearchPages = 4
	// radioPlaylists bounds how many playlists a station reads.
	radioPlaylists = 40
	// radioReaders is how many playlists are read at once.
	radioReaders = 6
)

type radioTrack struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Type        string `json:"type"`
	DurationMs  int64  `json:"duration_ms"`
	ExternalIDs struct {
		ISRC string `json:"isrc"`
	} `json:"external_ids"`
	Album struct {
		Name   string         `json:"name"`
		Images []spotifyImage `json:"images"`
	} `json:"album"`
	Artists []struct {
		Name string `json:"name"`
	} `json:"artists"`
}

// Radio implements provider.RadioProvider from listeners' playlists.
func (p *Provider) Radio(ctx context.Context, seed provider.Track, limit int) ([]provider.Track, error) {
	if !p.configured() {
		return nil, errors.New("spotify radio: no credentials configured")
	}
	if limit <= 0 {
		limit = 25
	}
	if len(seed.Artists) == 0 || seed.Title == "" {
		return nil, errors.New("spotify radio: the seed has no title or artist")
	}
	artist, title := seed.Artists[0], coreTitle(seed.Title)

	ids := p.radioPlaylistIDs(ctx, artist, title)
	if len(ids) == 0 {
		return nil, fmt.Errorf("spotify radio: no playlists found for %q by %q", title, artist)
	}

	type scored struct {
		track  radioTrack
		score  float64
		lists  int
		seenAt int
	}
	var (
		mu       sync.Mutex
		scores   = map[string]*scored{}
		withSeed int
		order    int
	)
	jobs := make(chan string)
	var wg sync.WaitGroup
	for range radioReaders {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for id := range jobs {
				tracks, err := p.radioPlaylistTracks(ctx, id)
				if err != nil || !containsSeed(tracks, artist, title) {
					continue
				}
				// A focused list says more than a catch-all: twenty songs like
				// this one count for more than two thousand favourites. And a
				// list mostly of the seed's own artist is a fan's list of
				// them, which says little about what sounds like the song:
				// it counts for less the more of it is theirs, and not at all
				// past half.
				theirs := 0
				for _, t := range tracks {
					if byArtist(t, artist) {
						theirs++
					}
				}
				share := float64(theirs) / float64(len(tracks))
				if share > 0.5 {
					continue
				}
				weight := (1 - share) * (1 - share) / math.Log2(2+float64(len(tracks)))
				mu.Lock()
				withSeed++
				seen := map[string]bool{}
				for _, t := range tracks {
					// One song under several ids (a single and its album) is
					// one song.
					key := songKey(t)
					if isSeed(t, artist, title) || seen[key] {
						continue
					}
					seen[key] = true
					entry := scores[key]
					if entry == nil {
						order++
						entry = &scored{track: t, seenAt: order}
						scores[key] = entry
					}
					entry.score += weight
					entry.lists++
				}
				mu.Unlock()
			}
		}()
	}
	for _, id := range ids {
		select {
		case jobs <- id:
		case <-ctx.Done():
		}
	}
	close(jobs)
	wg.Wait()

	if withSeed == 0 || len(scores) == 0 {
		return nil, fmt.Errorf("spotify radio: no playlist here has %q by %q in it", title, artist)
	}
	ranked := make([]*scored, 0, len(scores))
	for _, entry := range scores {
		ranked = append(ranked, entry)
	}
	sort.Slice(ranked, func(a, b int) bool {
		if ranked[a].score != ranked[b].score {
			return ranked[a].score > ranked[b].score
		}
		return ranked[a].seenAt < ranked[b].seenAt
	})
	out := make([]provider.Track, 0, min(limit, len(ranked)))
	for _, entry := range ranked {
		if len(out) >= limit {
			break
		}
		t := entry.track
		artists := make([]string, 0, len(t.Artists))
		for _, a := range t.Artists {
			if a.Name != "" {
				artists = append(artists, a.Name)
			}
		}
		out = append(out, provider.Track{
			ProviderTrackID: t.ID,
			Title:           t.Name,
			Artists:         artists,
			Album:           t.Album.Name,
			DurationMs:      t.DurationMs,
			ISRC:            t.ExternalIDs.ISRC,
			ArtworkURL:      bestImage(t.Album.Images),
		})
	}
	return out, nil
}

// radioPlaylistIDs searches for playlists the seed is likely in, a few ways,
// leaving out Spotify's own (their songs are closed to new apps).
func (p *Provider) radioPlaylistIDs(ctx context.Context, artist, title string) []string {
	// Not the artist alone: that finds "everything by" fan lists, and a
	// station of one artist's catalogue.
	queries := []string{title + " " + artist, "songs like " + title + " " + artist, "songs like " + title}
	var ids []string
	seen := map[string]bool{}
	for _, q := range queries {
		for page := 0; page < radioSearchPages && len(ids) < radioPlaylists; page++ {
			var answer struct {
				Playlists struct {
					Items []*struct {
						ID    string `json:"id"`
						Owner struct {
							ID string `json:"id"`
						} `json:"owner"`
					} `json:"items"`
					Next string `json:"next"`
				} `json:"playlists"`
			}
			endpoint := "/search?" + url.Values{
				"q": {q}, "type": {"playlist"},
				"limit": {strconv.Itoa(searchCap)}, "offset": {strconv.Itoa(page * searchCap)},
			}.Encode()
			if err := p.get(ctx, endpoint, &answer); err != nil {
				break
			}
			for _, item := range answer.Playlists.Items {
				if item == nil || item.ID == "" || seen[item.ID] || item.Owner.ID == "spotify" {
					continue
				}
				seen[item.ID] = true
				ids = append(ids, item.ID)
			}
			if answer.Playlists.Next == "" {
				break
			}
		}
	}
	return ids
}

// radioPlaylistTracks is a playlist's first hundred songs (a seed further down
// a longer list is missed: one page a playlist keeps a station to a few dozen
// requests).
func (p *Provider) radioPlaylistTracks(ctx context.Context, id string) ([]radioTrack, error) {
	var page struct {
		Items []struct {
			Item  radioTrack `json:"item"`
			Track radioTrack `json:"track"`
		} `json:"items"`
	}
	if err := p.get(ctx, "/playlists/"+url.PathEscape(id)+"/items?limit=100", &page); err != nil {
		return nil, err
	}
	out := make([]radioTrack, 0, len(page.Items))
	for _, entry := range page.Items {
		t := entry.Item
		if t.ID == "" {
			t = entry.Track
		}
		if t.ID == "" || (t.Type != "" && t.Type != "track") {
			continue // a local file, a removed song, or a podcast episode
		}
		out = append(out, t)
	}
	return out, nil
}

func containsSeed(tracks []radioTrack, artist, title string) bool {
	for _, t := range tracks {
		if isSeed(t, artist, title) {
			return true
		}
	}
	return false
}

// isSeed reports whether a song is the seed, in any of its versions: the same
// core title by the same artist.
func isSeed(t radioTrack, artist, title string) bool {
	return coreTitle(t.Name) == title && byArtist(t, artist)
}

// byArtist reports whether a song credits this artist.
func byArtist(t radioTrack, artist string) bool {
	for _, a := range t.Artists {
		if strings.EqualFold(strings.TrimSpace(a.Name), strings.TrimSpace(artist)) {
			return true
		}
	}
	return false
}

// songKey is how one song is known across its versions.
func songKey(t radioTrack) string {
	first := ""
	if len(t.Artists) > 0 {
		first = strings.ToLower(strings.TrimSpace(t.Artists[0].Name))
	}
	return first + "\x1f" + coreTitle(t.Name)
}

// coreTitle is a title without anything in brackets or after " - ",
// lower-cased: "Fantastic (from the series Arcane League of Legends)" and
// "Fantastic - Single Version" are both "fantastic".
func coreTitle(title string) string {
	var b strings.Builder
	depth := 0
	for _, r := range title {
		switch r {
		case '(', '[':
			depth++
		case ')', ']':
			if depth > 0 {
				depth--
			}
		default:
			if depth == 0 {
				b.WriteRune(r)
			}
		}
	}
	plain := b.String()
	if i := strings.Index(plain, " - "); i > 0 {
		plain = plain[:i]
	}
	return strings.ToLower(strings.Join(strings.Fields(plain), " "))
}

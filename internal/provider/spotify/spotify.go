// Package spotify is the metadata-only Spotify provider.
//
// Spotify streams are DRM-protected and can never be downloaded, so this
// provider searches and reports metadata — including the ISRC, which is the
// strongest cross-provider matching signal — and refuses to download anything.
// Its tracks are played through a rendition matched from a downloadable
// provider (see the resolution step in internal/match).
package spotify

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kyleraykbs/MusOak/internal/provider"
)

// Name is the provider id.
const Name = "spotify"

const (
	defaultAPIBase     = "https://api.spotify.com/v1"
	defaultTokenURL    = "https://accounts.spotify.com/api/token"
	defaultSearchLimit = 20
	// tokenSkew renews a little before the token actually expires.
	tokenSkew = 60 * time.Second
)

// Provider implements provider.Provider against the Spotify Web API using the
// client-credentials flow.
type Provider struct {
	clientID     string
	clientSecret string
	apiBase      string
	tokenURL     string
	http         *http.Client
	logger       *slog.Logger

	mu        sync.Mutex
	token     string
	expiresAt time.Time

	// limitedUntil is when Spotify said it may be asked again (its
	// Retry-After); nothing is sent before then. A new app's allowance is a
	// day's worth, and spending it on background work left searches refused
	// for 22 hours.
	limitedUntil time.Time
	// backgroundDay and backgroundUsed count today's background requests
	// against backgroundBudget.
	backgroundDay  string
	backgroundUsed int
}

// backgroundBudget is how many requests a day background work - the library
// sweep, the look for a new song's details - may make, so what people ask for
// always has the rest of Spotify's allowance.
const backgroundBudget = 300

// allow says whether a request may go now, and counts it when it is
// background work.
func (p *Provider) allow(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	if now.Before(p.limitedUntil) {
		return fmt.Errorf("%w: Spotify's request limit is used up until %s",
			provider.ErrRateLimited, p.limitedUntil.Local().Format("Mon 15:04"))
	}
	if provider.IsBackground(ctx) {
		day := now.Format("2006-01-02")
		if day != p.backgroundDay {
			p.backgroundDay, p.backgroundUsed = day, 0
		}
		if p.backgroundUsed >= backgroundBudget {
			return fmt.Errorf("%w: today's background allowance for Spotify is spent", provider.ErrRateLimited)
		}
		p.backgroundUsed++
	}
	return nil
}

// noteLimited records Spotify's own wait from a 429 answer.
func (p *Provider) noteLimited(resp *http.Response) {
	wait := time.Minute
	if seconds, err := strconv.Atoi(strings.TrimSpace(resp.Header.Get("Retry-After"))); err == nil && seconds > 0 {
		wait = time.Duration(seconds) * time.Second
	}
	p.mu.Lock()
	if until := time.Now().Add(wait); until.After(p.limitedUntil) {
		p.limitedUntil = until
	}
	p.mu.Unlock()
	p.logger.Warn("spotify: its request limit is reached; asking nothing until it says", "for", wait.Round(time.Minute).String())
}

// Throttled implements provider.Throttled.
func (p *Provider) Throttled(background bool) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	if now.Before(p.limitedUntil) {
		return true
	}
	return background && p.backgroundDay == now.Format("2006-01-02") && p.backgroundUsed >= backgroundBudget
}

// New returns the provider. Empty credentials are allowed at construction so
// that a misconfigured server fails on use with a clear message rather than at
// startup.
func New(clientID, clientSecret string, logger *slog.Logger) *Provider {
	if logger == nil {
		logger = slog.Default()
	}
	return &Provider{
		clientID:     clientID,
		clientSecret: clientSecret,
		apiBase:      defaultAPIBase,
		tokenURL:     defaultTokenURL,
		http:         &http.Client{Timeout: 20 * time.Second},
		logger:       logger,
	}
}

// Name implements provider.Provider.
func (p *Provider) Name() string { return Name }

// Capabilities implements provider.Provider: search only, never download.
func (p *Provider) Capabilities() provider.Caps {
	// Without credentials the Web API is not there, so search and browsing
	// cannot work. A public playlist still can - its embed page needs no
	// account, which is exactly what importing one from here is for.
	configured := p.configured()
	return provider.Caps{
		Search:        configured,
		Download:      false,
		SearchAlbums:  configured,
		SearchArtists: configured,
		// Spotify closed recommendations, related artists and top tracks to
		// new apps (checked 2026-12-19: 404 and 403 with a fresh app), so a
		// Spotify station can only fail: it is not offered.
		Radio:     false,
		Playlists: true,
	}
}

// configured reports whether the provider holds the credentials the Web API
// needs. A household without them can still read a playlist by its link.
func (p *Provider) configured() bool {
	return strings.TrimSpace(p.clientID) != "" && strings.TrimSpace(p.clientSecret) != ""
}

// MissingDeps implements provider.DependencyChecker: Spotify needs nothing
// beyond the credentials in the configuration.
func (p *Provider) MissingDeps() []string { return nil }

// Download always fails: Spotify audio cannot be fetched, so the server must
// never pretend it can.
func (p *Provider) Download(ctx context.Context, providerTrackID, destPath string, _ provider.ProgressFunc) error {
	return fmt.Errorf("%w: spotify streams are DRM-protected; resolve the track to a downloadable variant instead",
		provider.ErrDownloadUnsupported)
}

// Search implements provider.Provider.
func (p *Provider) Search(ctx context.Context, q string, opts provider.SearchOpts) ([]provider.Track, error) {
	want := opts.Limit
	if want <= 0 {
		want = defaultSearchLimit
	}
	if want > maxSearchResults {
		want = maxSearchResults
	}
	// Ten a page is all a new app may ask for: more is more pages, stopping
	// at a short one.
	var out []provider.Track
	for offset := 0; len(out) < want; offset += searchCap {
		page, err := p.searchPage(ctx, q, min(searchCap, want-len(out)), offset)
		if err != nil {
			if len(out) > 0 {
				break
			}
			return nil, err
		}
		out = append(out, page...)
		if len(page) < min(searchCap, want-len(out)+len(page)) {
			break
		}
	}
	return out, nil
}

// searchPage is one page of a song search.
func (p *Provider) searchPage(ctx context.Context, q string, limit, offset int) ([]provider.Track, error) {
	if err := p.allow(ctx); err != nil {
		return nil, err
	}
	token, err := p.accessToken(ctx)
	if err != nil {
		return nil, err
	}

	endpoint := p.apiBase + "/search?" + url.Values{
		"q":      {q},
		"type":   {"track"},
		"limit":  {strconv.Itoa(limit)},
		"offset": {strconv.Itoa(offset)},
	}.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")

	resp, err := p.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("spotify search: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusTooManyRequests {
		p.noteLimited(resp)
		return nil, fmt.Errorf("%w: Spotify asked to wait", provider.ErrRateLimited)
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		return nil, fmt.Errorf("spotify search: %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}

	var page struct {
		Tracks struct {
			Items []struct {
				ID         string `json:"id"`
				Name       string `json:"name"`
				DurationMs int64  `json:"duration_ms"`
				Artists    []struct {
					Name string `json:"name"`
				} `json:"artists"`
				Album struct {
					Name   string         `json:"name"`
					Images []spotifyImage `json:"images"`
				} `json:"album"`
				ExternalIDs struct {
					ISRC string `json:"isrc"`
				} `json:"external_ids"`
			} `json:"items"`
		} `json:"tracks"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&page); err != nil {
		return nil, fmt.Errorf("spotify search: parse response: %w", err)
	}

	tracks := make([]provider.Track, 0, len(page.Tracks.Items))
	for _, item := range page.Tracks.Items {
		if item.ID == "" {
			continue
		}
		artists := make([]string, 0, len(item.Artists))
		for _, artist := range item.Artists {
			if artist.Name != "" {
				artists = append(artists, artist.Name)
			}
		}
		tracks = append(tracks, provider.Track{
			ProviderTrackID: item.ID,
			Title:           item.Name,
			Artists:         artists,
			Album:           item.Album.Name,
			DurationMs:      item.DurationMs,
			ISRC:            strings.ToUpper(strings.TrimSpace(item.ExternalIDs.ISRC)),
			ArtworkURL:      bestImage(item.Album.Images),
		})
	}
	return tracks, nil
}

// SearchAlbums implements provider.AlbumSearcher.
func (p *Provider) SearchAlbums(ctx context.Context, q string, opts provider.SearchOpts) ([]provider.Album, error) {
	var page struct {
		Albums struct {
			Items []spotifyAlbum `json:"items"`
		} `json:"albums"`
	}
	if err := p.searchInto(ctx, q, "album", opts.Limit, &page); err != nil {
		return nil, err
	}
	albums := make([]provider.Album, 0, len(page.Albums.Items))
	for _, item := range page.Albums.Items {
		if item.ID == "" {
			continue
		}
		albums = append(albums, provider.Album{
			ProviderAlbumID: item.ID,
			Title:           item.Name,
			Artists:         item.artistNames(),
			Year:            yearOf(item.ReleaseDate),
			TrackCount:      item.TotalTracks,
			Kind:            item.kind(),
			ArtworkURL:      bestImage(item.Images),
		})
	}
	return albums, nil
}

// SearchArtists implements provider.ArtistSearcher.
func (p *Provider) SearchArtists(ctx context.Context, q string, opts provider.SearchOpts) ([]provider.Artist, error) {
	var page struct {
		Artists struct {
			Items []struct {
				ID     string         `json:"id"`
				Name   string         `json:"name"`
				Images []spotifyImage `json:"images"`
			} `json:"items"`
		} `json:"artists"`
	}
	if err := p.searchInto(ctx, q, "artist", opts.Limit, &page); err != nil {
		return nil, err
	}
	artists := make([]provider.Artist, 0, len(page.Artists.Items))
	for _, item := range page.Artists.Items {
		if item.ID == "" || item.Name == "" {
			continue
		}
		artists = append(artists, provider.Artist{
			ProviderArtistID: item.ID,
			Name:             item.Name,
			ArtworkURL:       bestImage(item.Images),
		})
	}
	return artists, nil
}

// SearchPlaylists implements provider.PlaylistSearcher: playlists are metadata
// here too, so a playlist's tracks still play through matched renditions.
func (p *Provider) SearchPlaylists(ctx context.Context, q string, opts provider.SearchOpts) ([]provider.Playlist, error) {
	if !p.configured() {
		// Searching needs the Web API. The embed page can be read but not
		// searched, so say what to do instead of failing obscurely.
		return nil, errors.New("spotify: no client credentials - import by link instead")
	}
	var page struct {
		Playlists struct {
			Items []struct {
				ID          string         `json:"id"`
				Name        string         `json:"name"`
				Description string         `json:"description"`
				Images      []spotifyImage `json:"images"`
				Tracks      struct {
					Total int `json:"total"`
				} `json:"tracks"`
				Owner struct {
					DisplayName string `json:"display_name"`
				} `json:"owner"`
			} `json:"items"`
		} `json:"playlists"`
	}
	if err := p.searchInto(ctx, q, "playlist", opts.Limit, &page); err != nil {
		return nil, err
	}
	playlists := make([]provider.Playlist, 0, len(page.Playlists.Items))
	for _, item := range page.Playlists.Items {
		if item.ID == "" || item.Name == "" {
			continue
		}
		playlists = append(playlists, provider.Playlist{
			ProviderPlaylistID: item.ID,
			Title:              item.Name,
			Owner:              item.Owner.DisplayName,
			Description:        item.Description,
			TrackCount:         item.Tracks.Total,
			ArtworkURL:         bestImage(item.Images),
		})
	}
	return playlists, nil
}

// Playlist implements provider.PlaylistSearcher.
func (p *Provider) Playlist(ctx context.Context, providerPlaylistID string) (*provider.PlaylistDetail, error) {
	// No credentials, no API - but a public playlist is readable from its embed
	// page, and its tracks are enough to find the same songs on a provider that
	// can be played. That is what an import needs.
	providerPlaylistID = spotifyID(providerPlaylistID)
	if !p.configured() {
		return p.publicPlaylist(ctx, providerPlaylistID)
	}
	var playlist struct {
		ID          string         `json:"id"`
		Name        string         `json:"name"`
		Description string         `json:"description"`
		Images      []spotifyImage `json:"images"`
		Tracks      struct {
			Total int `json:"total"`
		} `json:"tracks"`
		// What the API calls the playlist's songs since 2026; "tracks" before.
		Items struct {
			Total int `json:"total"`
		} `json:"items"`
		Owner struct {
			DisplayName string `json:"display_name"`
		} `json:"owner"`
	}
	if err := p.get(ctx, "/playlists/"+url.PathEscape(providerPlaylistID), &playlist); err != nil {
		return nil, err
	}

	type playlistTrack struct {
		ID         string `json:"id"`
		Name       string `json:"name"`
		DurationMs int64  `json:"duration_ms"`
		Album      struct {
			Name   string         `json:"name"`
			Images []spotifyImage `json:"images"`
		} `json:"album"`
		Artists []struct {
			Name string `json:"name"`
		} `json:"artists"`
	}
	// An entry names its song "item" since 2026 ("track" before); both are
	// read, so either answer imports.
	type playlistPage struct {
		Next  string `json:"next"`
		Items []struct {
			Item  playlistTrack `json:"item"`
			Track playlistTrack `json:"track"`
		} `json:"items"`
	}
	// A page is a hundred songs at most, and a playlist is often more: every
	// page is read, or a long playlist imports as its first hundred and says
	// nothing about the rest.
	var page playlistPage
	for offset, pages := 0, 0; pages < maxPages; pages++ {
		var next playlistPage
		// "/tracks" is forbidden to new apps since 2026; "/items" is the
		// same list.
		path := "/playlists/" + url.PathEscape(providerPlaylistID) + "/items?limit=100&offset=" + strconv.Itoa(offset)
		if err := p.get(ctx, path, &next); err != nil {
			return nil, err
		}
		page.Items = append(page.Items, next.Items...)
		offset += len(next.Items)
		if next.Next == "" || len(next.Items) == 0 {
			break
		}
	}

	detail := &provider.PlaylistDetail{
		Playlist: provider.Playlist{
			ProviderPlaylistID: providerPlaylistID,
			Title:              playlist.Name,
			Owner:              playlist.Owner.DisplayName,
			Description:        playlist.Description,
			TrackCount:         max(playlist.Tracks.Total, playlist.Items.Total),
			ArtworkURL:         bestImage(playlist.Images),
		},
		Tracks: make([]provider.Track, 0, len(page.Items)),
	}
	for _, entry := range page.Items {
		item := entry.Item
		if item.ID == "" {
			item = entry.Track
		}
		if item.ID == "" {
			continue // a local file or a removed track
		}
		artists := make([]string, 0, len(item.Artists))
		for _, artist := range item.Artists {
			if artist.Name != "" {
				artists = append(artists, artist.Name)
			}
		}
		artwork := bestImage(item.Album.Images)
		if artwork == "" {
			artwork = detail.ArtworkURL
		}
		detail.Tracks = append(detail.Tracks, provider.Track{
			ProviderTrackID: item.ID,
			Title:           item.Name,
			Artists:         artists,
			Album:           item.Album.Name,
			DurationMs:      item.DurationMs,
			ArtworkURL:      artwork,
		})
	}
	return detail, nil
}

// Album implements provider.AlbumSearcher.
func (p *Provider) Album(ctx context.Context, providerAlbumID string) (*provider.AlbumDetail, error) {
	providerAlbumID = spotifyID(providerAlbumID)
	var album spotifyAlbum
	if err := p.get(ctx, "/albums/"+url.PathEscape(providerAlbumID), &album); err != nil {
		return nil, err
	}

	type albumPage struct {
		Next  string `json:"next"`
		Items []struct {
			ID         string `json:"id"`
			Name       string `json:"name"`
			DurationMs int64  `json:"duration_ms"`
			Artists    []struct {
				Name string `json:"name"`
			} `json:"artists"`
		} `json:"items"`
	}
	// Fifty songs a page; a box set or a long compilation is more.
	var tracks albumPage
	for offset, pages := 0, 0; pages < maxPages; pages++ {
		var next albumPage
		path := "/albums/" + url.PathEscape(providerAlbumID) + "/tracks?limit=50&offset=" + strconv.Itoa(offset)
		if err := p.get(ctx, path, &next); err != nil {
			return nil, err
		}
		tracks.Items = append(tracks.Items, next.Items...)
		offset += len(next.Items)
		if next.Next == "" || len(next.Items) == 0 {
			break
		}
	}

	detail := &provider.AlbumDetail{
		Album: provider.Album{
			ProviderAlbumID: providerAlbumID,
			Title:           album.Name,
			Artists:         album.artistNames(),
			Year:            yearOf(album.ReleaseDate),
			TrackCount:      album.TotalTracks,
			Kind:            album.kind(),
			ArtworkURL:      bestImage(album.Images),
		},
		Tracks: make([]provider.Track, 0, len(tracks.Items)),
	}
	for _, item := range tracks.Items {
		if item.ID == "" {
			continue
		}
		artists := make([]string, 0, len(item.Artists))
		for _, artist := range item.Artists {
			if artist.Name != "" {
				artists = append(artists, artist.Name)
			}
		}
		if len(artists) == 0 {
			artists = detail.Artists
		}
		detail.Tracks = append(detail.Tracks, provider.Track{
			ProviderTrackID: item.ID,
			Title:           item.Name,
			Artists:         artists,
			Album:           album.Name,
			DurationMs:      item.DurationMs,
			ArtworkURL:      bestImage(album.Images),
		})
	}
	return detail, nil
}

// ArtistAlbums implements provider.ArtistSearcher.
func (p *Provider) ArtistAlbums(ctx context.Context, providerArtistID string) ([]provider.Album, error) {
	providerArtistID = spotifyID(providerArtistID)
	type discographyPage struct {
		Next  string         `json:"next"`
		Items []spotifyAlbum `json:"items"`
	}
	// Ten records a page is what the API allows a new app since 2026; an
	// artist with more has more pages.
	var items []spotifyAlbum
	for offset, pages := 0, 0; pages < maxPages; pages++ {
		var next discographyPage
		path := "/artists/" + url.PathEscape(providerArtistID) + "/albums?include_groups=album,single&limit=10&offset=" + strconv.Itoa(offset)
		if err := p.get(ctx, path, &next); err != nil {
			return nil, err
		}
		items = append(items, next.Items...)
		offset += len(next.Items)
		if next.Next == "" || len(next.Items) == 0 {
			break
		}
	}
	albums := make([]provider.Album, 0, len(items))
	for _, item := range items {
		if item.ID == "" {
			continue
		}
		artists := item.artistNames()
		if len(artists) == 0 {
			artists = []string{}
		}
		albums = append(albums, provider.Album{
			ProviderAlbumID: item.ID,
			Title:           item.Name,
			Artists:         artists,
			Year:            yearOf(item.ReleaseDate),
			TrackCount:      item.TotalTracks,
			Kind:            item.kind(),
			ArtworkURL:      bestImage(item.Images),
		})
	}
	return albums, nil
}

// spotifyImage is one cover size.
type spotifyImage struct {
	URL    string `json:"url"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
}

// bestImage picks the largest cover the provider offers.
func bestImage(images []spotifyImage) string {
	best, area := "", -1
	for _, image := range images {
		if image.URL == "" {
			continue
		}
		if size := image.Width * image.Height; size >= area {
			best, area = image.URL, size
		}
	}
	return best
}

// spotifyAlbum is the album shape both search and lookup return.
type spotifyAlbum struct {
	ID          string         `json:"id"`
	Name        string         `json:"name"`
	AlbumType   string         `json:"album_type"`
	ReleaseDate string         `json:"release_date"`
	TotalTracks int            `json:"total_tracks"`
	Images      []spotifyImage `json:"images"`
	Artists     []struct {
		Name string `json:"name"`
	} `json:"artists"`
}

// kind is what Spotify calls the release, in this server's words: a single is a
// single, and a compilation is a record like any other.
func (a spotifyAlbum) kind() string {
	if strings.EqualFold(strings.TrimSpace(a.AlbumType), "single") {
		return "single"
	}
	return "album"
}

func (a spotifyAlbum) artistNames() []string {
	names := make([]string, 0, len(a.Artists))
	for _, artist := range a.Artists {
		if artist.Name != "" {
			names = append(names, artist.Name)
		}
	}
	return names
}

func yearOf(releaseDate string) string {
	if len(releaseDate) >= 4 {
		return releaseDate[:4]
	}
	return ""
}

// searchCap is the most results one search may ask Spotify for: ten for an
// app made since its February 2026 rules (eleven answers 400 "Invalid
// limit"); fifty before.
const searchCap = 10

// maxSearchResults is the most songs one search gathers, a page at a time.
const maxSearchResults = 30

// searchInto runs a Spotify search of one type and decodes it.
func (p *Provider) searchInto(ctx context.Context, q, kind string, limit int, out any) error {
	if limit <= 0 {
		limit = defaultSearchLimit
	}
	if limit > searchCap {
		limit = searchCap
	}
	endpoint := "/search?" + url.Values{
		"q":     {q},
		"type":  {kind},
		"limit": {strconv.Itoa(limit)},
	}.Encode()
	return p.get(ctx, endpoint, out)
}

// get performs an authenticated GET against the Web API.
func (p *Provider) get(ctx context.Context, path string, out any) error {
	if err := p.allow(ctx); err != nil {
		return err
	}
	token, err := p.accessToken(ctx)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.apiBase+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")

	resp, err := p.http.Do(req)
	if err != nil {
		return fmt.Errorf("spotify %s: %w", path, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusTooManyRequests {
		p.noteLimited(resp)
		return fmt.Errorf("%w: Spotify asked to wait", provider.ErrRateLimited)
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		return fmt.Errorf("spotify %s: %s: %s", path, resp.Status, strings.TrimSpace(string(body)))
	}
	if out == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("spotify %s: parse response: %w", path, err)
	}
	return nil
}

// maxPages bounds how many pages one list is read in: ten thousand songs of a
// playlist, which is Spotify's own ceiling, and a loop that cannot run away if
// the API keeps saying there is more.
const maxPages = 100

// spotifyID is the bare id out of whatever was pasted: a share link
// (open.spotify.com/playlist/ID?si=...), a URI (spotify:playlist:ID) or the id
// with a tracking query still on it. Sent as it was, `ID?si=...` became part of
// the API path and Spotify answered that the id was empty.
func spotifyID(raw string) string {
	id := strings.TrimSpace(raw)
	if cut := strings.IndexAny(id, "?#"); cut >= 0 {
		id = id[:cut]
	}
	id = strings.TrimRight(id, "/")
	if slash := strings.LastIndexAny(id, "/:"); slash >= 0 {
		id = id[slash+1:]
	}
	return id
}

// accessToken returns a cached client-credentials token, fetching a new one
// when it is missing or about to expire.
func (p *Provider) accessToken(ctx context.Context) (string, error) {
	if p.clientID == "" || p.clientSecret == "" {
		return "", fmt.Errorf("spotify: clientId and clientSecret must be configured")
	}

	p.mu.Lock()
	if p.token != "" && time.Now().Before(p.expiresAt) {
		token := p.token
		p.mu.Unlock()
		return token, nil
	}
	p.mu.Unlock()

	form := url.Values{"grant_type": {"client_credentials"}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(p.clientID+":"+p.clientSecret)))

	resp, err := p.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("spotify: token request: %w", err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("spotify: token request failed: %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}

	var payload struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return "", fmt.Errorf("spotify: parse token response: %w", err)
	}
	if payload.AccessToken == "" {
		return "", fmt.Errorf("spotify: token response carried no access token")
	}

	expiresIn := time.Duration(payload.ExpiresIn) * time.Second
	if expiresIn <= tokenSkew {
		expiresIn = tokenSkew + time.Minute
	}

	p.mu.Lock()
	p.token = payload.AccessToken
	p.expiresAt = time.Now().Add(expiresIn - tokenSkew)
	p.mu.Unlock()

	p.logger.Debug("spotify: obtained a client-credentials token", "expires_in", payload.ExpiresIn)
	return payload.AccessToken, nil
}

var (
	_ provider.Provider          = (*Provider)(nil)
	_ provider.DependencyChecker = (*Provider)(nil)
)

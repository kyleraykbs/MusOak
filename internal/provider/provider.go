// Package provider defines the plugin boundary for music sources.
//
// Nothing outside this package and its subpackages knows what YT Music or
// Spotify are: providers are registered as a name plus a capability set, and
// the rest of the server treats them uniformly.
package provider

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Caps describes what a provider can do. Spotify, for instance, can search but
// never download: its audio is DRM-protected, so its tracks are only playable
// through a matched variant from a downloadable provider.
type Caps struct {
	Search   bool
	Download bool
	// SearchAlbums and SearchArtists report collection browsing.
	SearchAlbums  bool
	SearchArtists bool
	// Radio reports that the provider can build a station from a seed track.
	Radio bool
	// RadioFromMetadata reports that the station is grown from the seed's
	// title, artists and ISRC rather than the provider's own rendition of it:
	// a service that only suggests songs (Last.fm, Deezer's radio) has no
	// rendition of anything, and is not asked for one.
	RadioFromMetadata bool
	// RadioFromArtist reports that the station is grown from the seed's
	// artist, not the song (Deezer's artist radio): its suggestions are
	// ranked against the seed and only the closest kept.
	RadioFromArtist bool
	// Playlists reports that the provider can search its playlists and list
	// their tracks. A playlist belongs to one provider: two services offering
	// the same name are different lists, so they are never merged.
	Playlists bool
}

// Track is a provider's search hit, before cross-provider matching.
type Track struct {
	ProviderTrackID string
	Title           string
	Artists         []string
	Album           string
	DurationMs      int64
	ISRC            string
	// ArtworkURL is the best image the provider offers for this recording.
	ArtworkURL string
	// Video marks a music video rather than the recording: its audio carries the
	// video's intro and skits, so it is a last resort where a song will do.
	Video bool
}

// SearchOpts tunes a search.
type SearchOpts struct {
	Limit int
}

// Album is a provider's album hit.
type Album struct {
	ProviderAlbumID string
	Title           string
	Artists         []string
	Year            string
	TrackCount      int
	// Kind is what the release is: "album", "single" or "ep", or "" when the
	// provider does not say. A single is how one song came out, not a record, so
	// the caller decides where it belongs rather than counting it among an
	// artist's albums.
	Kind string
	// ArtworkURL is the best cover the provider offers.
	ArtworkURL string
}

// YearValue reads a provider's year field as a number. The field is a string and
// sometimes a full date, and only the year is ever compared: an album's own year
// is its earliest release, and that is what an artist's albums are ordered by.
func YearValue(year string) (int, bool) {
	digits := strings.TrimSpace(year)
	if len(digits) > 4 {
		digits = digits[:4]
	}
	value, err := strconv.Atoi(digits)
	if err != nil || value <= 0 {
		return 0, false
	}
	return value, true
}

// Artist is a provider's artist hit.
type Artist struct {
	ProviderArtistID string
	Name             string
	// ArtworkURL is the best portrait the provider offers.
	ArtworkURL string
}

// Playlist is a provider's playlist hit.
type Playlist struct {
	ProviderPlaylistID string
	Title              string
	// Owner is who the playlist belongs to on the provider, which is not the
	// same as the user here.
	Owner       string
	Description string
	TrackCount  int
	// ArtworkURL is the best image the provider offers.
	ArtworkURL string
}

// PlaylistDetail is a playlist with its tracks, in playlist order.
type PlaylistDetail struct {
	Playlist
	Tracks []Track
}

// AlbumDetail is an album with its tracklist, in album order.
type AlbumDetail struct {
	Album
	Tracks []Track
}

// AlbumSearcher is implemented by providers that can browse albums.
type AlbumSearcher interface {
	SearchAlbums(ctx context.Context, q string, opts SearchOpts) ([]Album, error)
	// Album returns the tracklist of one provider album.
	Album(ctx context.Context, providerAlbumID string) (*AlbumDetail, error)
}

// ArtistSearcher is implemented by providers that can browse artists.
type ArtistSearcher interface {
	SearchArtists(ctx context.Context, q string, opts SearchOpts) ([]Artist, error)
	// ArtistAlbums lists everything an artist released - albums and singles
	// alike, the whole discography rather than the first page of it - each with
	// its Kind, so the caller can tell a record from a single.
	ArtistAlbums(ctx context.Context, providerArtistID string) ([]Album, error)
}

// PlaylistSearcher is implemented by providers that can search their playlists
// and list what is in one.
type PlaylistSearcher interface {
	SearchPlaylists(ctx context.Context, q string, opts SearchOpts) ([]Playlist, error)
	// Playlist returns the tracks of one provider playlist, in its own order.
	Playlist(ctx context.Context, providerPlaylistID string) (*PlaylistDetail, error)
}

// RadioProvider is implemented by providers that can build a station from a
// seed track, which is how a radio mixes the sources the caller picked.
type RadioProvider interface {
	Radio(ctx context.Context, seed Track, limit int) ([]Track, error)
}

// Provider is one music source.
type Provider interface {
	Name() string
	Capabilities() Caps
	Search(ctx context.Context, q string, opts SearchOpts) ([]Track, error)
	// Download writes an Ogg/Opus file at destPath, whose parent directory
	// must exist. It is only called when Capabilities().Download is true.
	//
	// progress is how the provider says what it is doing while it works; it may
	// be nil, it is called from the download goroutine, and it must not block.
	// A provider that has nothing to report simply never calls it, and the
	// manager falls back to watching the file grow.
	Download(ctx context.Context, providerTrackID, destPath string, progress ProgressFunc) error
}

// Progress is how a provider describes its own work while it fetches a track.
//
// Only the provider can answer this: it is the one running yt-dlp, and it is
// the one that knows how large the file is going to be and when it has moved
// from fetching to converting. The manager used to guess instead - three
// invented fractions for "started", "fetched" and "done" - which is why a
// progress bar in a client had nothing to show.
//
// Stage names the work: "download" while bytes are arriving, "convert" while
// the file is being written from the fetched source. Done and Total are in that
// stage's unit - bytes for a download, milliseconds for a conversion - and
// Total <= 0 means there is no count to give (a live stream with no length
// reported, a conversion of an unknown length).
type Progress struct {
	Stage string
	Done  int64
	Total int64
}

// ProgressFunc receives a provider's progress reports. Nil is allowed.
type ProgressFunc func(Progress)

// Stages a download passes through, as a client sees them. The provider owns
// the first two; the manager reports the last.
const (
	StageDownload = "download"
	StageConvert  = "convert"
	StageStore    = "store"
)

// DependencyChecker is implemented by providers that shell out to binaries, so
// the daemon can report missing tooling at startup.
type DependencyChecker interface {
	MissingDeps() []string
}

var (
	// ErrDownloadUnsupported means the provider cannot be downloaded from.
	ErrDownloadUnsupported = errors.New("provider does not support downloads")
	// ErrRadioUnsupported means the provider cannot build a radio.
	ErrRadioUnsupported = errors.New("provider does not support radio")
	// ErrNotEnabled means no such provider is registered.
	ErrNotEnabled = errors.New("provider not enabled")
	// ErrPlaylistsUnsupported means the provider cannot browse playlists.
	ErrPlaylistsUnsupported = errors.New("provider does not support playlists")
)

// Result is one provider's contribution to a fan-out search. A provider that
// failed reports its error here; the other results stay usable.
type Result struct {
	Provider string
	Tracks   []Track
	Err      error
	// Note is what a radio source says about how it built its station, when
	// that is worth telling the listener (see RadioNoter); empty otherwise.
	Note *RadioNote
}

// RadioNote is a radio source saying how its station differs from what was
// asked: Kind "artist" is a song radio that fell back to the seed's artist
// because it did not know the song.
type RadioNote struct {
	Kind    string
	Message string
}

// RadioNoter is a RadioProvider that can say how it built its station.
type RadioNoter interface {
	RadioWithNote(ctx context.Context, seed Track, limit int) ([]Track, *RadioNote, error)
}

// AlbumResult is one provider's contribution to an album search.
type AlbumResult struct {
	Provider string
	Albums   []Album
	Err      error
}

// PlaylistResult is one provider's contribution to a playlist search.
type PlaylistResult struct {
	Provider  string
	Playlists []Playlist
	Err       error
}

// ArtistResult is one provider's contribution to an artist search.
type ArtistResult struct {
	Provider string
	Artists  []Artist
	Err      error
}

// Registry holds the enabled providers, and the builders for the ones that are
// not enabled but can still answer about a playlist.
type Registry struct {
	mu        sync.RWMutex
	providers map[string]Provider
	order     []string
	// browsing builds a provider that is not enabled but can still be asked
	// about a playlist; browsed is what it built, built once each. See
	// RegisterBrowsing.
	browsing map[string]func() (Provider, error)
	browsed  map[string]Provider
	timeout  time.Duration
	logger   *slog.Logger
}

// NewRegistry returns an empty registry. perProviderTimeout bounds each
// provider's share of a search.
func NewRegistry(logger *slog.Logger, perProviderTimeout time.Duration) *Registry {
	if logger == nil {
		logger = slog.Default()
	}
	return &Registry{
		providers: make(map[string]Provider),
		browsing:  make(map[string]func() (Provider, error)),
		browsed:   make(map[string]Provider),
		timeout:   perProviderTimeout,
		logger:    logger,
	}
}

// RegisterBrowsing adds a provider that is *not* one of the server's enabled
// ones but can still be asked about a playlist.
//
// A playlist is a list of names - artist and title - and reading one is not the
// same act as serving it: Spotify's public embed page answers for any public
// playlist with no account at all, so a link to one is importable whether or not
// Spotify is enabled on this server. Only the playlist read consults this
// (Registry.Playlist); search, matching and serving keep to the enabled set, so
// a fallback can never quietly become a provider the server didn't ask for.
func (r *Registry) RegisterBrowsing(name string, build func() (Provider, error)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.browsing[name] = build
}

// Register adds a provider. A later registration under the same name wins.
func (r *Registry) Register(p Provider) {
	r.mu.Lock()
	defer r.mu.Unlock()
	name := p.Name()
	if _, ok := r.providers[name]; !ok {
		r.order = append(r.order, name)
	}
	r.providers[name] = p
}

// Get returns the provider by name.
func (r *Registry) Get(name string) (Provider, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	p, ok := r.providers[name]
	return p, ok
}

// browsingProvider builds (once) a provider that is not enabled but can be
// asked about a playlist. A build that fails is not remembered: the next import
// may be the one that works.
func (r *Registry) browsingProvider(name string) (Provider, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if p, built := r.browsed[name]; built {
		return p, true
	}
	build, ok := r.browsing[name]
	if !ok {
		return nil, false
	}
	p, err := build()
	if err != nil {
		r.logger.Warn("provider: a browsing provider could not be built", "provider", name, "error", err)
		return nil, false
	}
	r.browsed[name] = p
	return p, true
}

// Names lists registered providers in registration order.
func (r *Registry) Names() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return append([]string(nil), r.order...)
}

// All lists registered providers in registration order.
func (r *Registry) All() []Provider {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Provider, 0, len(r.order))
	for _, name := range r.order {
		out = append(out, r.providers[name])
	}
	return out
}

// Search fans out to every searchable provider concurrently and returns one
// result per provider, in registration order. One provider failing (or timing
// out) never fails the whole search; providers that cannot search are skipped.
func (r *Registry) Search(ctx context.Context, q string, opts SearchOpts) []Result {
	return r.search(ctx, r.All(), q, opts)
}

// SearchSome fans out to only the providers named, preserving registration
// order. An empty names list means every provider, exactly like Search. The
// fan-out and error handling are identical to Search's: each provider gets its
// own timeout and one provider's failure is reported in its Result without
// failing the rest.
func (r *Registry) SearchSome(ctx context.Context, names []string, q string, opts SearchOpts) []Result {
	return r.search(ctx, r.selectProviders(names), q, opts)
}

func (r *Registry) search(ctx context.Context, providers []Provider, q string, opts SearchOpts) []Result {
	results := make([]Result, len(providers))
	var wg sync.WaitGroup
	for i, p := range providers {
		if !p.Capabilities().Search {
			results[i] = Result{Provider: p.Name(), Err: errNotSearchable}
			continue
		}
		wg.Add(1)
		go func(i int, p Provider) {
			defer wg.Done()
			cctx, cancel := context.WithTimeout(ctx, r.timeout)
			defer cancel()
			tracks, err := p.Search(cctx, q, opts)
			if err != nil {
				r.logger.Warn("provider search failed", "provider", p.Name(), "query", q, "error", err)
			}
			results[i] = Result{Provider: p.Name(), Tracks: tracks, Err: err}
		}(i, p)
	}
	wg.Wait()
	return results
}

// selectProviders keeps the registered providers named, in registration order.
// An empty names list keeps every provider.
func (r *Registry) selectProviders(names []string) []Provider {
	providers := r.All()
	if len(names) == 0 {
		return providers
	}
	want := make(map[string]struct{}, len(names))
	for _, name := range names {
		want[name] = struct{}{}
	}
	kept := make([]Provider, 0, len(providers))
	for _, p := range providers {
		if _, ok := want[p.Name()]; ok {
			kept = append(kept, p)
		}
	}
	return kept
}

// errNotSearchable marks providers that are registered but cannot search.
var errNotSearchable = errors.New("provider does not support search")

// IsSearchable reports whether a result came from a provider that ran a search.
func (r Result) IsSearchable() bool { return !errors.Is(r.Err, errNotSearchable) }

// IsSearchable reports whether an album result came from a provider that ran a
// search, rather than from one that cannot browse albums at all.
func (r AlbumResult) IsSearchable() bool { return !errors.Is(r.Err, errNotSearchable) }

// IsSearchable reports whether an artist result came from a provider that ran a
// search, rather than from one that cannot browse artists at all.
func (r ArtistResult) IsSearchable() bool { return !errors.Is(r.Err, errNotSearchable) }

// IsSearchable reports whether a playlist result came from a provider that ran
// a search, rather than from one that cannot browse playlists at all.
func (r PlaylistResult) IsSearchable() bool { return !errors.Is(r.Err, errNotSearchable) }

// Download routes a download to a provider, refusing providers without the
// capability (Spotify) and unknown names.
func (r *Registry) Download(ctx context.Context, name, providerTrackID, destPath string, progress ProgressFunc) error {
	p, ok := r.Get(name)
	if !ok {
		return fmt.Errorf("%w: %s", ErrNotEnabled, name)
	}
	if !p.Capabilities().Download {
		return fmt.Errorf("%w: %s", ErrDownloadUnsupported, name)
	}
	return p.Download(ctx, providerTrackID, destPath, progress)
}

// MissingDeps maps provider name to the binaries it needs but cannot find.
func (r *Registry) MissingDeps() map[string][]string {
	out := make(map[string][]string)
	for _, p := range r.All() {
		checker, ok := p.(DependencyChecker)
		if !ok {
			continue
		}
		if missing := checker.MissingDeps(); len(missing) > 0 {
			out[p.Name()] = missing
		}
	}
	return out
}

// SearchAlbums fans out to the providers that can browse albums.
func (r *Registry) SearchAlbums(ctx context.Context, q string, opts SearchOpts) []AlbumResult {
	return r.searchAlbums(ctx, r.All(), q, opts)
}

// SearchSomeAlbums is SearchAlbums restricted to the providers named; an empty
// names list means every provider, exactly like SearchAlbums.
func (r *Registry) SearchSomeAlbums(ctx context.Context, names []string, q string, opts SearchOpts) []AlbumResult {
	return r.searchAlbums(ctx, r.selectProviders(names), q, opts)
}

func (r *Registry) searchAlbums(ctx context.Context, providers []Provider, q string, opts SearchOpts) []AlbumResult {
	results := make([]AlbumResult, len(providers))
	var wg sync.WaitGroup

	for i, p := range providers {
		searcher, ok := p.(AlbumSearcher)
		if !ok || !p.Capabilities().SearchAlbums {
			results[i] = AlbumResult{Provider: p.Name(), Err: errNotSearchable}
			continue
		}
		wg.Add(1)
		go func(i int, p Provider, searcher AlbumSearcher) {
			defer wg.Done()
			cctx, cancel := context.WithTimeout(ctx, r.timeout)
			defer cancel()
			albums, err := searcher.SearchAlbums(cctx, q, opts)
			if err != nil {
				r.logger.Warn("provider album search failed", "provider", p.Name(), "query", q, "error", err)
			}
			results[i] = AlbumResult{Provider: p.Name(), Albums: albums, Err: err}
		}(i, p, searcher)
	}
	wg.Wait()
	return results
}

// SearchPlaylists fans out to the providers that can browse playlists.
func (r *Registry) SearchPlaylists(ctx context.Context, q string, opts SearchOpts) []PlaylistResult {
	return r.searchPlaylists(ctx, r.All(), q, opts)
}

// SearchSomePlaylists is SearchPlaylists restricted to the providers named; an
// empty names list means every provider, exactly like SearchPlaylists.
func (r *Registry) SearchSomePlaylists(ctx context.Context, names []string, q string, opts SearchOpts) []PlaylistResult {
	return r.searchPlaylists(ctx, r.selectProviders(names), q, opts)
}

func (r *Registry) searchPlaylists(ctx context.Context, providers []Provider, q string, opts SearchOpts) []PlaylistResult {
	results := make([]PlaylistResult, len(providers))
	var wg sync.WaitGroup

	for i, p := range providers {
		searcher, ok := p.(PlaylistSearcher)
		if !ok || !p.Capabilities().Playlists {
			results[i] = PlaylistResult{Provider: p.Name(), Err: errNotSearchable}
			continue
		}
		wg.Add(1)
		go func(i int, p Provider, searcher PlaylistSearcher) {
			defer wg.Done()
			cctx, cancel := context.WithTimeout(ctx, r.timeout)
			defer cancel()
			playlists, err := searcher.SearchPlaylists(cctx, q, opts)
			if err != nil {
				r.logger.Warn("provider playlist search failed", "provider", p.Name(), "query", q, "error", err)
			}
			results[i] = PlaylistResult{Provider: p.Name(), Playlists: playlists, Err: err}
		}(i, p, searcher)
	}
	wg.Wait()
	return results
}

// Playlist lists one provider playlist's tracks.
func (r *Registry) Playlist(ctx context.Context, name, providerPlaylistID string) (*PlaylistDetail, error) {
	p, ok := r.Get(name)
	if !ok {
		// Not one of the server's providers - but a platform that answers for a
		// playlist without an account still can (see RegisterBrowsing), and a
		// playlist somebody wants to bring over is usually a public one.
		p, ok = r.browsingProvider(name)
		if !ok {
			return nil, fmt.Errorf("%w: %s", ErrNotEnabled, name)
		}
	}
	searcher, ok := p.(PlaylistSearcher)
	if !ok || !p.Capabilities().Playlists {
		return nil, fmt.Errorf("%w: %s", ErrPlaylistsUnsupported, name)
	}
	// One provider's share of the wait, the same as a fan-out gives it: a
	// provider that never answers otherwise holds this request, and every
	// hand-over and artist sync behind it, until the client gives up.
	cctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	return searcher.Playlist(cctx, providerPlaylistID)
}

// SearchArtists fans out to the providers that can browse artists.
func (r *Registry) SearchArtists(ctx context.Context, q string, opts SearchOpts) []ArtistResult {
	return r.searchArtists(ctx, r.All(), q, opts)
}

// SearchSomeArtists is SearchArtists restricted to the providers named; an
// empty names list means every provider, exactly like SearchArtists.
func (r *Registry) SearchSomeArtists(ctx context.Context, names []string, q string, opts SearchOpts) []ArtistResult {
	return r.searchArtists(ctx, r.selectProviders(names), q, opts)
}

func (r *Registry) searchArtists(ctx context.Context, providers []Provider, q string, opts SearchOpts) []ArtistResult {
	results := make([]ArtistResult, len(providers))
	var wg sync.WaitGroup

	for i, p := range providers {
		searcher, ok := p.(ArtistSearcher)
		if !ok || !p.Capabilities().SearchArtists {
			results[i] = ArtistResult{Provider: p.Name(), Err: errNotSearchable}
			continue
		}
		wg.Add(1)
		go func(i int, p Provider, searcher ArtistSearcher) {
			defer wg.Done()
			cctx, cancel := context.WithTimeout(ctx, r.timeout)
			defer cancel()
			artists, err := searcher.SearchArtists(cctx, q, opts)
			if err != nil {
				r.logger.Warn("provider artist search failed", "provider", p.Name(), "query", q, "error", err)
			}
			results[i] = ArtistResult{Provider: p.Name(), Artists: artists, Err: err}
		}(i, p, searcher)
	}
	wg.Wait()
	return results
}

// Album fetches one provider's album.
func (r *Registry) Album(ctx context.Context, name, providerAlbumID string) (*AlbumDetail, error) {
	p, ok := r.Get(name)
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrNotEnabled, name)
	}
	searcher, ok := p.(AlbumSearcher)
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrNotSearchableByAlbum, name)
	}
	// One provider's share of the wait, the same as a fan-out gives it.
	cctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	return searcher.Album(cctx, providerAlbumID)
}

// ArtistAlbums lists one provider artist's albums.
func (r *Registry) ArtistAlbums(ctx context.Context, name, providerArtistID string) ([]Album, error) {
	p, ok := r.Get(name)
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrNotEnabled, name)
	}
	searcher, ok := p.(ArtistSearcher)
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrNotSearchableByArtist, name)
	}
	// One provider's share of the wait, the same as a fan-out gives it.
	cctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	return searcher.ArtistAlbums(cctx, providerArtistID)
}

// Radio builds a station from seed using exactly the named providers, so a
// caller can choose what the radio is made of. Providers that are missing,
// disabled or unable to build a radio are reported instead of being skipped
// silently.
func (r *Registry) Radio(ctx context.Context, names []string, seed Track, limit int) []Result {
	results := make([]Result, len(names))
	var wg sync.WaitGroup

	for i, name := range names {
		p, ok := r.Get(name)
		if !ok {
			results[i] = Result{Provider: name, Err: fmt.Errorf("%w: %s", ErrNotEnabled, name)}
			continue
		}
		radio, ok := p.(RadioProvider)
		if !ok || !p.Capabilities().Radio {
			results[i] = Result{Provider: name, Err: fmt.Errorf("%w: %s", ErrRadioUnsupported, name)}
			continue
		}
		wg.Add(1)
		go func(i int, p Provider, radio RadioProvider) {
			defer wg.Done()
			cctx, cancel := context.WithTimeout(ctx, r.timeout)
			defer cancel()
			var (
				tracks []Track
				note   *RadioNote
				err    error
			)
			if noter, ok := p.(RadioNoter); ok {
				tracks, note, err = noter.RadioWithNote(cctx, seed, limit)
			} else {
				tracks, err = radio.Radio(cctx, seed, limit)
			}
			if err != nil {
				r.logger.Warn("provider radio failed", "provider", p.Name(), "seed", seed.ProviderTrackID, "error", err)
			}
			results[i] = Result{Provider: p.Name(), Tracks: tracks, Err: err, Note: note}
		}(i, p, radio)
	}
	wg.Wait()
	return results
}

var (
	// ErrNotSearchableByAlbum means the provider cannot browse albums.
	ErrNotSearchableByAlbum = errors.New("provider cannot browse albums")
	// ErrNotSearchableByArtist means the provider cannot browse artists.
	ErrNotSearchableByArtist = errors.New("provider cannot browse artists")
)

// backgroundKey marks a context as work nobody is waiting on.
type backgroundKey struct{}

// Background marks ctx as work nobody is waiting on - a library sweep, the
// look for a song's other platforms - so a platform that rations its requests
// can keep its allowance for what people ask for.
func Background(ctx context.Context) context.Context {
	return context.WithValue(ctx, backgroundKey{}, true)
}

// IsBackground reports whether ctx is work nobody is waiting on.
func IsBackground(ctx context.Context) bool {
	background, _ := ctx.Value(backgroundKey{}).(bool)
	return background
}

// ErrRateLimited is a platform refusing requests for now, by its own limits.
var ErrRateLimited = errors.New("rate limited")

// Throttled is a platform that can say it is not to be asked for now: it has
// said to wait, or (background) the allowance kept for background work is
// spent.
type Throttled interface {
	Throttled(background bool) bool
}

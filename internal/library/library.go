// Package library browses and synchronises the collections that sit above
// tracks: albums and artists, each of which exists once canonically while its
// provider releases hang off it as variants. Provider playlists are browsed
// here too, but they stay provider-scoped: two services offering a playlist of
// the same name are different lists, so they are never merged.
//
// Synchronising means going the other way from a provider: fetching a release's
// tracklist, matching every track into the canonical library, and attaching the
// result to the album. That is what makes an album from one source playable
// through the renditions of another.
package library

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/kyleraykbs/MusOak/internal/match"
	"github.com/kyleraykbs/MusOak/internal/provider"
	"github.com/kyleraykbs/MusOak/internal/store"
)

// maxProviderAlbums bounds how many releases of one kind an artist's catalogue
// read takes, so a prolific artist cannot turn one page into thousands of
// provider reads. The newest are the ones kept, which is the order a page shows
// them in.
const maxProviderAlbums = 50

// releasePause is how long a catalogue read waits between two releases. YouTube
// Music refuses a burst - asking for a whole artist at once leaves some releases
// unreadable, and before this they stayed empty - so a catalogue read that takes
// a few seconds is a far better trade than a page full of holes.
const releasePause = 250 * time.Millisecond

// Errors.
var (
	// ErrNoAlbum means the album does not exist.
	ErrNoAlbum = errors.New("album not found")
	// ErrNoArtist means the artist does not exist.
	ErrNoArtist = errors.New("artist not found")
	// ErrNoSources means the collection has no provider release to sync from.
	ErrNoSources = errors.New("nothing to sync from: search for it on a provider first")
	// ErrNoPlaylist means the provider playlist does not exist.
	ErrNoPlaylist = errors.New("playlist not found")
)

// ProviderError is one provider's failure during a browse or a sync; the rest
// of the work still stands.
type ProviderError struct {
	Provider string
	Error    string
}

// Store is the repository slice the library needs.
type Store interface {
	store.TrackRepo
	store.VariantRepo
	store.AlbumRepo
	store.ArtistRepo
	store.ExternalPlaylistRepo
	store.PlaylistRepo
}

// Service browses and syncs albums and artists.
type Service struct {
	db        Store
	providers *provider.Registry
	matcher   *match.Matcher
	logger    *slog.Logger

	// catalogues are the artist catalogue reads, by artist: one at a time per
	// artist, and the last one kept while it is still fresh.
	catalogueMu sync.Mutex
	catalogues  map[uuid.UUID]*catalogue

	// releaseMisses is when an album was last looked for on the providers and
	// not found, by album. An album with no release to read is asked about
	// again only once releaseRetry has passed, not on every view of its page.
	releaseMisses sync.Map
}

// New returns the service.
func New(db Store, providers *provider.Registry, matcher *match.Matcher, logger *slog.Logger) *Service {
	if logger == nil {
		logger = slog.Default()
	}
	return &Service{
		db: db, providers: providers, matcher: matcher, logger: logger,
		catalogues: map[uuid.UUID]*catalogue{},
	}
}

// Album is an album with everything a caller needs to show it.
type Album struct {
	Album    store.Album
	Artists  []store.Artist
	Variants []store.AlbumVariant
	Tracks   []store.Track
	// TrackArtists is the credit list per track, in the same order as Tracks.
	TrackArtists [][]store.Artist
}

// Artist is an artist with their provider pages and albums.
type Artist struct {
	Artist   store.Artist
	Variants []store.ArtistVariant
	Albums   []store.Album
}

// SyncResult reports what a sync did.
type SyncResult struct {
	AlbumID   uuid.UUID
	Providers []string
	Added     int
	Tracks    []store.Track
	Errors    []ProviderError
}

// PlaylistSyncResult reports what syncing a provider playlist did.
type PlaylistSyncResult struct {
	Playlist store.ExternalPlaylist
	Added    int
	Tracks   []store.Track
}

// ArtistSyncResult reports what an artist sync did.
type ArtistSyncResult struct {
	ArtistID  uuid.UUID
	Providers []string
	Albums    []store.Album
	Added     int
	Errors    []ProviderError
}

// SearchAlbums fans out to the album-capable providers and matches every hit
// into the canonical library, so the same record from two sources is one album.
// An empty providers list searches every provider.
func (s *Service) SearchAlbums(
	ctx context.Context, query string, limit int, providers []string,
) ([]store.Album, []ProviderError, error) {
	results := s.providers.SearchSomeAlbums(ctx, providers, query, provider.SearchOpts{Limit: limit})

	var (
		albums   []store.Album
		seen     = map[uuid.UUID]bool{}
		problems []ProviderError
	)
	for _, result := range results {
		if result.Err != nil {
			if result.IsSearchable() {
				problems = append(problems, ProviderError{Provider: result.Provider, Error: result.Err.Error()})
			}
			continue
		}
		for _, hit := range result.Albums {
			album, _, _, err := s.matcher.MatchAlbum(ctx, result.Provider, hit)
			if err != nil {
				return nil, problems, fmt.Errorf("match %s/%s: %w", result.Provider, hit.ProviderAlbumID, err)
			}
			if seen[album.ID] {
				continue
			}
			seen[album.ID] = true
			albums = append(albums, *album)
		}
	}
	return albums, problems, nil
}

// SearchArtists fans out to the artist-capable providers. An empty providers
// list searches every provider.
func (s *Service) SearchArtists(
	ctx context.Context, query string, limit int, providers []string,
) ([]store.Artist, []ProviderError, error) {
	results := s.providers.SearchSomeArtists(ctx, providers, query, provider.SearchOpts{Limit: limit})

	var (
		artists  []store.Artist
		seen     = map[uuid.UUID]bool{}
		problems []ProviderError
	)
	for _, result := range results {
		if result.Err != nil {
			if result.IsSearchable() {
				problems = append(problems, ProviderError{Provider: result.Provider, Error: result.Err.Error()})
			}
			continue
		}
		for _, hit := range result.Artists {
			artist, _, _, err := s.matcher.MatchArtist(ctx, result.Provider, hit)
			if err != nil {
				return nil, problems, fmt.Errorf("match %s/%s: %w", result.Provider, hit.ProviderArtistID, err)
			}
			if seen[artist.ID] {
				continue
			}
			seen[artist.ID] = true
			artists = append(artists, *artist)
		}
	}
	return artists, problems, nil
}

// SearchPlaylists fans out to the playlist-capable providers and records every
// hit, so the library can serve its cover and remember what it synced. An
// empty providers list searches every provider.
func (s *Service) SearchPlaylists(
	ctx context.Context, query string, limit int, providers []string,
) ([]store.ExternalPlaylist, []ProviderError, error) {
	results := s.providers.SearchSomePlaylists(ctx, providers, query, provider.SearchOpts{Limit: limit})

	var (
		playlists []store.ExternalPlaylist
		seen      = map[uuid.UUID]bool{}
		problems  []ProviderError
	)
	for _, result := range results {
		if result.Err != nil {
			if result.IsSearchable() {
				problems = append(problems, ProviderError{Provider: result.Provider, Error: result.Err.Error()})
			}
			continue
		}
		for _, hit := range result.Playlists {
			stored, _, err := s.db.UpsertExternalPlaylist(ctx, &store.ExternalPlaylist{
				Provider:           result.Provider,
				ProviderPlaylistID: hit.ProviderPlaylistID,
				Title:              hit.Title,
				Owner:              hit.Owner,
				Description:        hit.Description,
				TrackCount:         hit.TrackCount,
				ArtworkURL:         hit.ArtworkURL,
			})
			if err != nil {
				return nil, problems, fmt.Errorf("store playlist %s/%s: %w",
					result.Provider, hit.ProviderPlaylistID, err)
			}
			if seen[stored.ID] {
				continue
			}
			seen[stored.ID] = true
			playlists = append(playlists, *stored)
		}
	}
	return playlists, problems, nil
}

// ProviderPlaylistByPlatform reads a playlist the library has never seen, by
// the id the platform uses for it. It is the same read as ProviderPlaylist with
// one fewer question asked: a link to a playlist is enough to look at it, and
// nothing is written on the way - the row appears when somebody imports it.
func (s *Service) ProviderPlaylistByPlatform(ctx context.Context, providerName, platformPlaylistID string) ([]provider.Track, error) {
	detail, err := s.providers.Playlist(ctx, providerName, platformPlaylistID)
	if err != nil {
		return nil, fmt.Errorf("read playlist %s/%s: %w", providerName, platformPlaylistID, err)
	}
	return detail.Tracks, nil
}

// ProviderPlaylist reads a platform playlist as it stands: its metadata and the
// tracks in the provider's own order, straight from the provider.
//
// Nothing is written - no metadata, no track, no match - so opening a playlist
// to look at it costs one provider read and leaves the library exactly as it
// was. Bringing the tracks in is a separate, explicit act (SyncPlaylist); a
// click that browses a playlist is not an import.
func (s *Service) ProviderPlaylist(ctx context.Context, playlistID uuid.UUID) (*store.ExternalPlaylist, []provider.Track, error) {
	playlist, err := s.db.ExternalPlaylist(ctx, playlistID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, nil, fmt.Errorf("%w: %s", ErrNoPlaylist, playlistID)
		}
		return nil, nil, err
	}
	detail, err := s.providers.Playlist(ctx, playlist.Provider, playlist.ProviderPlaylistID)
	if err != nil {
		return nil, nil, fmt.Errorf("read playlist %s: %w", playlist.Title, err)
	}
	return playlist, detail.Tracks, nil
}

// GetPlaylist loads a provider playlist with the tracks synced from it.
func (s *Service) GetPlaylist(ctx context.Context, playlistID uuid.UUID) (*store.ExternalPlaylist, []store.Track, error) {
	playlist, err := s.db.ExternalPlaylist(ctx, playlistID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, nil, fmt.Errorf("%w: %s", ErrNoPlaylist, playlistID)
		}
		return nil, nil, err
	}
	tracks, err := s.db.ExternalPlaylistTracks(ctx, playlistID)
	if err != nil {
		return nil, nil, err
	}
	return playlist, tracks, nil
}

// PlaylistImportResult says what an import brought over.
type PlaylistImportResult struct {
	// Playlist is the account's own playlist, the one that was created.
	Playlist *store.Playlist
	// Source is the provider playlist it was copied from.
	Source provider.Playlist
	// Added is how many tracks the playlist now holds.
	Added int
	// Playable is how many of them ended up with a rendition that can be
	// played; the rest are metadata until something can be found for them.
	Playable int
	Errors   []ProviderError
	// Review is every song somebody should look at: the ones nothing could be
	// found for, and the ones found only by a loose match.
	Review []ImportReview
}

// ImportReview is one song an import could not settle by itself.
type ImportReview struct {
	TrackID    uuid.UUID
	Position   int
	Title      string
	Artists    []string
	DurationMs int64
	// Problem is "missing" (nothing to play was found) or "unsure" (a loose
	// match is playing and is to be checked).
	Problem string
	// Suggestion is a loose candidate for a missing song that is already
	// another song in the library, for a person to confirm.
	Suggestion *match.Suggestion
}

// Import review problems.
const (
	ReviewMissing = "missing"
	ReviewUnsure  = "unsure"
)

// ImportPlaylist copies a provider's playlist into one of the account's own.
//
// Each track is matched into the canonical library, and then resolved: that
// second step is the point of the whole thing. A Spotify playlist has no audio
// here, so its songs are looked for on a provider that does have them - the
// household ends up with its own playlist of renditions it can play.
//
// A song that cannot be settled does not stop the import: it is noted, handed
// to `review` as it is found (nil for no interest), and the whole list comes
// back in the result for somebody to go through at the end.
func (s *Service) ImportPlaylist(
	ctx context.Context, userID uuid.UUID, providerName, providerPlaylistID, name string,
	progress func(done, total int), review func(ImportReview),
) (*PlaylistImportResult, error) {
	detail, err := s.providers.Playlist(ctx, providerName, providerPlaylistID)
	if err != nil {
		return nil, err
	}
	if len(detail.Tracks) == 0 {
		return nil, fmt.Errorf("%w: %s is empty", ErrNoPlaylist, providerPlaylistID)
	}

	result := &PlaylistImportResult{Source: detail.Playlist}
	total := len(detail.Tracks)
	if progress != nil {
		progress(0, total)
	}
	ids := make([]uuid.UUID, 0, total)
	for index, hit := range detail.Tracks {
		track, _, err := s.matcher.Attach(ctx, providerName, hit)
		if err != nil {
			result.Errors = append(result.Errors, ProviderError{Provider: providerName, Error: err.Error()})
		} else {
			ids = append(ids, track.ID)
			resolved, err := s.matcher.ResolveDetail(ctx, track.ID)
			note := ImportReview{
				TrackID: track.ID, Position: len(ids) - 1,
				Title: hit.Title, Artists: hit.Artists, DurationMs: hit.DurationMs,
			}
			switch {
			case err == nil && resolved.Loose:
				result.Playable++
				note.Problem = ReviewUnsure
			case err == nil:
				result.Playable++
				// Strictly matched now, but a loose match from an earlier
				// import that nobody has checked is still a question.
				if stored, lookupErr := s.db.Track(ctx, track.ID); lookupErr == nil && stored.Unverified() {
					note.Problem = ReviewUnsure
				}
			case errors.Is(err, match.ErrNoPlayableVariant):
				note.Problem = ReviewMissing
				note.Suggestion = resolved.Suggestion
			}
			if note.Problem != "" {
				result.Review = append(result.Review, note)
				if review != nil {
					review(note)
				}
			}
		}
		// One track at a time is the only honest measure of this job: each one
		// is a provider search.
		if progress != nil {
			progress(index+1, total)
		}
	}
	if len(ids) == 0 {
		return nil, fmt.Errorf("%w: nothing in %s could be matched", ErrNoPlaylist, providerPlaylistID)
	}

	title := strings.TrimSpace(name)
	if title == "" {
		title = strings.TrimSpace(detail.Title)
	}
	if title == "" {
		title = "Imported playlist"
	}
	playlist := &store.Playlist{UserID: userID, Name: title, Public: true}
	if err := s.db.CreatePlaylist(ctx, playlist); err != nil {
		return nil, err
	}
	if err := s.db.AppendPlaylistItems(ctx, playlist.ID, ids); err != nil {
		return nil, err
	}
	result.Playlist = playlist
	result.Added = len(ids)
	s.logger.Info("playlist imported", "playlist", playlist.ID, "provider", providerName,
		"source", providerPlaylistID, "tracks", result.Added, "playable", result.Playable)
	return result, nil
}

// SyncPlaylist pulls a provider playlist's tracks into the canonical library,
// in the playlist's own order, and returns them. Syncing twice is harmless: the
// tracklist is replaced, not appended to.
func (s *Service) SyncPlaylist(
	ctx context.Context, playlistID uuid.UUID, providers []string,
) (*PlaylistSyncResult, error) {
	playlist, err := s.db.ExternalPlaylist(ctx, playlistID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, fmt.Errorf("%w: %s", ErrNoPlaylist, playlistID)
		}
		return nil, err
	}
	if len(providers) > 0 && !containsString(providers, playlist.Provider) {
		return nil, fmt.Errorf("%w: %s", ErrNoSources, playlist.Title)
	}

	detail, err := s.providers.Playlist(ctx, playlist.Provider, playlist.ProviderPlaylistID)
	if err != nil {
		return nil, fmt.Errorf("sync playlist %s: %w", playlist.Title, err)
	}

	// The playlist's own metadata is fresher than the search hit's.
	if _, _, err := s.db.UpsertExternalPlaylist(ctx, &store.ExternalPlaylist{
		Provider:           playlist.Provider,
		ProviderPlaylistID: playlist.ProviderPlaylistID,
		Title:              detail.Title,
		Owner:              detail.Owner,
		Description:        detail.Description,
		TrackCount:         detail.TrackCount,
		ArtworkURL:         detail.ArtworkURL,
	}); err != nil {
		return nil, err
	}

	ids := make([]uuid.UUID, 0, len(detail.Tracks))
	for _, hit := range detail.Tracks {
		track, _, err := s.matcher.Attach(ctx, playlist.Provider, hit)
		if err != nil {
			return nil, fmt.Errorf("match %s/%s: %w", playlist.Provider, hit.ProviderTrackID, err)
		}
		ids = append(ids, track.ID)
	}

	added, err := s.db.SetExternalPlaylistTracks(ctx, playlistID, ids)
	if err != nil {
		return nil, err
	}
	tracks, err := s.db.ExternalPlaylistTracks(ctx, playlistID)
	if err != nil {
		return nil, err
	}
	stored, err := s.db.ExternalPlaylist(ctx, playlistID)
	if err != nil {
		return nil, err
	}

	s.logger.Info("playlist synced", "playlist", playlistID, "provider", playlist.Provider,
		"tracks", len(tracks), "added", added)
	return &PlaylistSyncResult{Playlist: *stored, Added: added, Tracks: tracks}, nil
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

// GetAlbum loads an album with its credits, releases and tracks.
func (s *Service) GetAlbum(ctx context.Context, albumID uuid.UUID) (*Album, error) {
	stored, err := s.db.Album(ctx, albumID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, fmt.Errorf("%w: %s", ErrNoAlbum, albumID)
		}
		return nil, err
	}

	out := &Album{Album: *stored}
	if out.Artists, err = s.db.AlbumArtists(ctx, albumID); err != nil {
		return nil, err
	}
	if out.Variants, err = s.db.AlbumVariants(ctx, albumID); err != nil {
		return nil, err
	}
	if out.Tracks, err = s.db.AlbumTracks(ctx, albumID); err != nil {
		return nil, err
	}
	// The credits of the whole tracklist in one read: a tracklist of twenty
	// songs was twenty queries, one per song.
	trackIDs := make([]uuid.UUID, 0, len(out.Tracks))
	for i := range out.Tracks {
		trackIDs = append(trackIDs, out.Tracks[i].ID)
	}
	artists, err := s.db.TrackArtistsFor(ctx, trackIDs)
	if err != nil {
		return nil, err
	}
	for i := range out.Tracks {
		out.TrackArtists = append(out.TrackArtists, artists[out.Tracks[i].ID])
	}
	return out, nil
}

// GetArtist loads an artist with their provider pages and albums.
func (s *Service) GetArtist(ctx context.Context, artistID uuid.UUID) (*Artist, error) {
	stored, err := s.db.Artist(ctx, artistID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, fmt.Errorf("%w: %s", ErrNoArtist, artistID)
		}
		return nil, err
	}

	out := &Artist{Artist: *stored}
	if out.Variants, err = s.db.ArtistVariants(ctx, artistID); err != nil {
		return nil, err
	}
	if out.Albums, err = s.db.AlbumsForArtist(ctx, artistID); err != nil {
		return nil, err
	}
	return out, nil
}

// SyncAlbum pulls the tracklists of an album's provider releases into the
// canonical library. With no providers named it syncs every release it knows;
// with resolve it also makes sure each track has something playable.
func (s *Service) SyncAlbum(ctx context.Context, albumID uuid.UUID, providers []string, resolve bool) (*SyncResult, error) {
	album, err := s.db.Album(ctx, albumID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, fmt.Errorf("%w: %s", ErrNoAlbum, albumID)
		}
		return nil, err
	}

	variants, err := s.db.AlbumVariants(ctx, albumID)
	if err != nil {
		return nil, err
	}
	selected := selectByProvider(variants, providers, albumProvider)
	if len(selected) == 0 {
		return nil, fmt.Errorf("%w: %s", ErrNoSources, album.Title)
	}

	result := &SyncResult{AlbumID: albumID, Providers: providerNames(selected, albumProvider)}
	// Attaching a track links it to its album, so the album's own tracklist is
	// already growing while the loop runs: what the sync added is the album's
	// growth, not what AppendAlbumTracks had left to insert.
	before, err := s.db.AlbumTracks(ctx, albumID)
	if err != nil {
		return nil, err
	}
	for _, variant := range selected {
		detail, err := s.albumDetail(ctx, variant)
		if err != nil {
			result.Errors = append(result.Errors, ProviderError{Provider: variant.Provider, Error: err.Error()})
			continue
		}
		// The release's size is what tells a client whether this album is
		// complete, and the tracklist is the only place to learn it.
		if err := s.db.SetAlbumVariantTrackCount(ctx, variant.ID, len(detail.Tracks)); err != nil {
			return nil, err
		}
		// Read whole: what this release has is what is coming, whatever count
		// anybody listed for it. See releaseComplete.
		if err := s.db.MarkAlbumVariantRead(ctx, variant.ID, time.Now()); err != nil {
			return nil, err
		}

		ids := make([]uuid.UUID, 0, len(detail.Tracks))
		for _, hit := range detail.Tracks {
			track, _, err := s.matcher.Attach(ctx, variant.Provider, hit)
			if err != nil {
				// One song that will not attach is not the rest of the album.
				// It is said out loud and the tracklist carries on without it:
				// stopping here left every song after it missing, which reads as
				// an album the library only half knows.
				result.Errors = append(result.Errors, ProviderError{
					Provider: variant.Provider,
					Error:    fmt.Sprintf("%s: %v", hit.Title, err),
				})
				continue
			}
			ids = append(ids, track.ID)
		}
		if _, err := s.db.AppendAlbumTracks(ctx, albumID, ids); err != nil {
			return nil, err
		}
		s.logger.Info("album synced", "album", albumID, "provider", variant.Provider,
			"tracks", len(ids))
	}

	tracks, err := s.db.AlbumTracks(ctx, albumID)
	if err != nil {
		return nil, err
	}
	result.Tracks = tracks
	result.Added = len(tracks) - len(before)

	// An album found without credits learns them from its own tracklist, so a
	// bare provider result becomes a properly attributed album.
	if credits, err := s.db.AlbumArtists(ctx, albumID); err == nil && len(credits) == 0 {
		for _, track := range tracks {
			artists, err := s.db.TrackArtists(ctx, track.ID)
			if err != nil {
				return nil, err
			}
			if len(artists) == 0 {
				continue
			}
			names := make([]string, 0, len(artists))
			for _, artist := range artists {
				names = append(names, artist.Name)
			}
			if err := s.db.SetAlbumArtists(ctx, albumID, names); err != nil {
				return nil, err
			}
			break
		}
	}

	if resolve {
		for _, track := range tracks {
			if _, err := s.matcher.Resolve(ctx, track.ID); err != nil && !errors.Is(err, match.ErrNoPlayableVariant) {
				return nil, err
			}
		}
	}
	return result, nil
}

// SyncArtist records an artist's provider pages, then pulls their albums (and,
// when asked, each album's tracklist) into the canonical library.
func (s *Service) SyncArtist(ctx context.Context, artistID uuid.UUID, providers []string, syncAlbums, resolve bool) (*ArtistSyncResult, error) {
	artist, err := s.db.Artist(ctx, artistID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, fmt.Errorf("%w: %s", ErrNoArtist, artistID)
		}
		return nil, err
	}

	variants, err := s.db.ArtistVariants(ctx, artistID)
	if err != nil {
		return nil, err
	}
	selected := selectByProvider(variants, providers, artistProvider)
	if len(selected) == 0 {
		return nil, fmt.Errorf("%w: %s", ErrNoSources, artist.Name)
	}

	result := &ArtistSyncResult{ArtistID: artistID, Providers: providerNames(selected, artistProvider)}

	// What this artist released, split the way an artist's page shows it: the
	// records, the singles, and the container the singles are collected into.
	var (
		albums      []matchedRelease
		singles     []matchedRelease
		matched     []matchedRelease
		containerID uuid.UUID
	)

	// Each provider's albums are fetched in parallel; the database writes below
	// stay on this goroutine.
	type fetched struct {
		provider string
		albums   []provider.Album
		err      error
	}
	results := make([]fetched, len(selected))
	var wg sync.WaitGroup
	for i, variant := range selected {
		wg.Add(1)
		go func(i int, variant store.ArtistVariant) {
			defer wg.Done()
			albums, err := s.providers.ArtistAlbums(ctx, variant.Provider, variant.ProviderArtistID)
			results[i] = fetched{provider: variant.Provider, albums: albums, err: err}
		}(i, variant)
	}
	wg.Wait()

	for _, fetched := range results {
		if fetched.err != nil {
			result.Errors = append(result.Errors, ProviderError{Provider: fetched.provider, Error: fetched.err.Error()})
			continue
		}
		for _, hit := range fetched.albums {
			release := matchedRelease{provider: fetched.provider, hit: hit}
			if isSingleRelease(hit.Kind) {
				singles = append(singles, release)
			} else {
				albums = append(albums, release)
			}
		}
	}

	// The newest releases are the ones a page shows first and the ones the cap
	// keeps, so the order is settled before anything is stored.
	albums = capReleases(newestFirst(albums))
	singles = capReleases(newestFirst(singles))
	for _, group := range []matchedReleaseGroup{{albums, false}, {singles, true}} {
		for _, release := range group.releases {
			album, _, _, err := s.matcher.MatchAlbum(ctx, release.provider, release.hit)
			if err != nil {
				return nil, fmt.Errorf("match %s/%s: %w", release.provider, release.hit.ProviderAlbumID, err)
			}
			if err := s.db.AttachAlbumArtist(ctx, album.ID, artistID); err != nil {
				return nil, err
			}
			matched = append(matched, matchedRelease{album: *album, single: group.single})
			result.Albums = append(result.Albums, *album)
		}
	}

	// One row for everything the artist released as a single, so their page can
	// list records and singles apart. It exists only when there are singles.
	if len(singles) > 0 {
		container, err := s.db.EnsureSinglesAlbum(ctx, artistID)
		if err != nil {
			return nil, err
		}
		containerID = container.ID
		if !hasAlbum(result.Albums, container.ID) {
			result.Albums = append(result.Albums, *container)
		}
	}

	if syncAlbums {
		// Records first, then the singles: the songs panel fills with what a
		// listener thinks of first. The pause between reads is what keeps the
		// endpoint answering - asked for a whole catalogue at once it starts
		// refusing, and an album refused is an album with no songs.
		for index, entry := range matched {
			if index > 0 {
				sleepContext(ctx, releasePause)
			}
			synced, err := s.SyncAlbum(ctx, entry.album.ID, nil, resolve)
			if err != nil {
				result.Errors = append(result.Errors, ProviderError{Provider: entry.album.Title, Error: err.Error()})
				continue
			}
			result.Added += synced.Added
			result.Errors = append(result.Errors, synced.Errors...)
			if entry.single && containerID != uuid.Nil {
				if _, err := s.db.AppendAlbumTracks(ctx, containerID, trackIDs(synced.Tracks)); err != nil {
					result.Errors = append(result.Errors, ProviderError{Provider: entry.album.Title, Error: err.Error()})
				}
			}
		}
	}
	return result, nil
}

// matchedRelease is one provider release of an artist's page, before matching.
type matchedRelease struct {
	provider string
	hit      provider.Album
	// album and single are set once the release is matched: the canonical album
	// it belongs to, and whether it was a single rather than a record.
	album  store.Album
	single bool
}

// matchedReleaseGroup is one half of a discography: the records, or the singles.
type matchedReleaseGroup struct {
	releases []matchedRelease
	single   bool
}

// isSingleRelease reports whether a release is a song's release rather than a
// record: a single or an EP, which is a single with a few more songs on it.
func isSingleRelease(kind string) bool {
	return kind == store.ReleaseKindSingle || kind == store.ReleaseKindEP
}

// newestFirst orders releases by the year they came out, newest first, with the
// ones nobody dated last: an undated release is not from year zero.
func newestFirst(releases []matchedRelease) []matchedRelease {
	out := append([]matchedRelease(nil), releases...)
	sort.SliceStable(out, func(i, j int) bool {
		left, leftOK := provider.YearValue(out[i].hit.Year)
		right, rightOK := provider.YearValue(out[j].hit.Year)
		if leftOK != rightOK {
			return leftOK
		}
		if left != right {
			return left > right
		}
		return out[i].hit.Title < out[j].hit.Title
	})
	return out
}

// capReleases bounds one half of a discography, keeping the newest.
func capReleases(releases []matchedRelease) []matchedRelease {
	if len(releases) > maxProviderAlbums {
		return releases[:maxProviderAlbums]
	}
	return releases
}

func hasAlbum(albums []store.Album, id uuid.UUID) bool {
	for i := range albums {
		if albums[i].ID == id {
			return true
		}
	}
	return false
}

func trackIDs(tracks []store.Track) []uuid.UUID {
	ids := make([]uuid.UUID, 0, len(tracks))
	for i := range tracks {
		ids = append(ids, tracks[i].ID)
	}
	return ids
}

// sleepContext waits, unless the caller has given up first.
func sleepContext(ctx context.Context, d time.Duration) {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}

// albumDetail reads one release's tracklist, asking a second time when the first
// read fails. The endpoint refuses bursts - a whole artist asked for at once
// leaves some releases unreadable - and a refusal is over in a moment.
func (s *Service) albumDetail(ctx context.Context, variant store.AlbumVariant) (*provider.AlbumDetail, error) {
	detail, err := s.providers.Album(ctx, variant.Provider, variant.ProviderAlbumID)
	if err == nil {
		return detail, nil
	}
	sleepContext(ctx, releasePause)
	return s.providers.Album(ctx, variant.Provider, variant.ProviderAlbumID)
}

// albumProvider and artistProvider read the provider name out of the two
// release types, the only thing the shared helpers above cannot know.
func albumProvider(v store.AlbumVariant) string   { return v.Provider }
func artistProvider(v store.ArtistVariant) string { return v.Provider }

// selectByProvider keeps the releases whose provider is named, or everything
// when none is named. Order follows the request. The provider name is read
// through name, so albums and artists share the one implementation rather than
// carrying two that differ only in their element type.
func selectByProvider[T any](variants []T, providers []string, name func(T) string) []T {
	if len(providers) == 0 {
		return variants
	}
	out := make([]T, 0, len(variants))
	for _, want := range providers {
		for _, variant := range variants {
			if name(variant) == want {
				out = append(out, variant)
			}
		}
	}
	return out
}

// providerNames lists the providers of a set of releases, once each, in the
// order they appear.
func providerNames[T any](variants []T, name func(T) string) []string {
	out := make([]string, 0, len(variants))
	seen := map[string]bool{}
	for _, variant := range variants {
		if provider := name(variant); !seen[provider] {
			seen[provider] = true
			out = append(out, provider)
		}
	}
	return out
}

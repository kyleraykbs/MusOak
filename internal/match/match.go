// Package match merges provider hits into canonical tracks.
//
// One recording exists once in the library; every provider's rendition of it
// (and every local file of it) hangs off the same canonical track as a
// variant. Matching is signal-based, in priority order:
//
//  1. identical ISRC — conclusive, score 1;
//  2. otherwise a weighted score over the normalized title, the artist sets,
//     the album and the duration, compared against a configured threshold.
//
// Durations more than about five seconds apart are never the same recording:
// that is a hard cut before scoring.
package match

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/kyleraykbs/MusOak/internal/provider"
	"github.com/kyleraykbs/MusOak/internal/store"
)

// DurationToleranceMs is how far two renditions may differ and still be the
// same recording; provider metadata rounds to the second.
const DurationToleranceMs int64 = 5000

// Signal weights for the non-ISRC score. They sum to 1.
const (
	weightTitle    = 0.40
	weightArtists  = 0.25
	weightAlbum    = 0.15
	weightDuration = 0.20
)

// SearchTimeout bounds each provider search during resolution.
const SearchTimeout = 15 * time.Second

// resolveLimit is how many provider hits a resolution step considers.
const resolveLimit = 10

// backgroundSlots is how many songs are matched against the other platforms at
// once, and BackgroundMatchTimeout how long one song's match may take.
const (
	backgroundSlots        = 2
	BackgroundMatchTimeout = 2 * time.Minute
)

// ErrNoPlayableVariant means the track still has no downloadable rendition
// after resolution: nothing matched.
var ErrNoPlayableVariant = errors.New("no downloadable variant available")

// ErrUnknownProvider means the provider a caller named is not registered.
var ErrUnknownProvider = errors.New("unknown provider")

// Candidate is one side of a comparison.
type Candidate struct {
	Title      string
	Artists    []string
	Album      string
	DurationMs int64
	ISRC       string
}

// scored is a candidate with its comparison keys worked out once. Normalising
// is the expensive half of scoring - a title goes through six regular
// expressions - and a candidate compared against many others (a search hit
// against every track in the library) would otherwise be reduced again for
// each of them, on a side that does not change.
type scored struct {
	title    string
	album    string
	artists  map[string]bool
	names    []string
	duration int64
	isrc     string
}

func keysOf(c Candidate) scored {
	return scored{
		title:    NormalizeTitle(c.Title),
		album:    NormalizeTitle(c.Album),
		artists:  artistSet(c.Artists),
		names:    c.Artists,
		duration: c.DurationMs,
		isrc:     c.ISRC,
	}
}

// Score returns the similarity of two candidates in [0,1]. Identical ISRCs
// short-circuit to 1; durations that cannot be the same recording return 0.
//
// Only the signals both sides actually carry are weighed: an untagged local
// file must still be able to match its track on title and duration alone,
// while two tracks that both name their artist and album are held to them.
func Score(a, b Candidate) float64 {
	return keysOf(a).score(keysOf(b))
}

// score is Score with both sides already reduced to their keys.
func (a scored) score(b scored) float64 {
	if a.isrc != "" && b.isrc != "" && strings.EqualFold(strings.TrimSpace(a.isrc), strings.TrimSpace(b.isrc)) {
		return 1
	}
	if a.duration > 0 && b.duration > 0 && absDiff(a.duration, b.duration) > DurationToleranceMs {
		return 0
	}

	signals := []struct {
		weight float64
		value  float64
		known  bool
	}{
		{weightTitle, titleSimilarityKeys(a.title, b.title), a.title != "" && b.title != ""},
		{weightArtists, artistSimilaritySets(a.names, a.artists, b.names, b.artists), len(a.artists) > 0 && len(b.artists) > 0},
		{weightAlbum, albumSimilarityKeys(a.album, b.album), a.album != "" && b.album != ""},
		{weightDuration, durationSimilarity(a.duration, b.duration), a.duration > 0 && b.duration > 0},
	}

	var totalWeight, weighted float64
	for _, signal := range signals {
		if !signal.known {
			continue
		}
		totalWeight += signal.weight
		weighted += signal.weight * signal.value
	}
	if totalWeight == 0 {
		return 0
	}
	return weighted / totalWeight
}

// titleSimilarityKeys compares two titles that are already normalised.
func titleSimilarityKeys(na, nb string) float64 {
	switch {
	case na == "" || nb == "":
		return 0
	case na == nb:
		return 1
	}
	return jaccard(tokens(na), tokens(nb))
}

// artistSimilaritySets compares two credits lists from the normalised sets the
// caller already holds; the raw names are kept for the word fallback below.
func artistSimilaritySets(a []string, na map[string]bool, b []string, nb map[string]bool) float64 {
	if len(na) == 0 || len(nb) == 0 {
		// Unknown credits are neutral rather than disqualifying: an untagged
		// local file should still be able to join its track.
		return 0.5
	}
	if score := jaccard(na, nb); score > 0 {
		return score
	}
	// The same credits arrive spelled differently. Spotify's public playlist
	// pages give one joined line per track, so a name with a comma in it looks
	// like two people ("Tyler, The Creator" becomes "Tyler" and "The Creator"),
	// and a featured artist can be credited on one side and not the other.
	// Comparing the words of the credits, rather than the names they were split
	// into, is what makes those the same artists.
	if score := jaccard(artistWords(a), artistWords(b)); score > 0 {
		return score
	}
	return 0
}

// artistWords is every word of every credit: what a credit line still shares
// when it was split, joined or trimmed differently.
func artistWords(names []string) map[string]bool {
	out := make(map[string]bool)
	for _, name := range names {
		for word := range tokens(NormalizeArtist(name)) {
			out[word] = true
		}
	}
	return out
}

// albumSimilarityKeys compares two albums that are already normalised.
func albumSimilarityKeys(na, nb string) float64 {
	switch {
	case na == "" || nb == "":
		return 0.5
	case na == nb:
		return 1
	}
	return 0
}

func durationSimilarity(a, b int64) float64 {
	if a <= 0 || b <= 0 {
		return 0.5
	}
	diff := absDiff(a, b)
	if diff > DurationToleranceMs {
		return 0
	}
	return 1 - float64(diff)/float64(DurationToleranceMs)
}

func artistSet(names []string) map[string]bool {
	out := make(map[string]bool, len(names))
	for _, name := range names {
		if key := NormalizeArtist(name); key != "" {
			out[key] = true
		}
	}
	return out
}

func jaccard(a, b map[string]bool) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	inter := 0
	for k := range a {
		if b[k] {
			inter++
		}
	}
	union := len(a) + len(b) - inter
	if union == 0 {
		return 0
	}
	return float64(inter) / float64(union)
}

func absDiff(a, b int64) int64 {
	if a > b {
		return a - b
	}
	return b - a
}

// Store is the repository slice matching needs: tracks and their renditions,
// plus the collection tables (albums, artists and their provider releases).
type Store interface {
	store.TrackRepo
	store.VariantRepo
	store.AlbumRepo
	store.ArtistRepo
	store.ArtworkRepo
}

// Group is a canonical track with the variants that matched onto it.
type Group struct {
	Track    store.Track
	Variants []store.Variant
}

// Matcher merges provider hits into canonical tracks.
type Matcher struct {
	db        Store
	providers *provider.Registry
	threshold float64
	logger    *slog.Logger

	// mu serialises the write half of attaching: creating a canonical track and
	// the rendition rows under it. The library search that decides what to
	// write runs outside it, so one slow match no longer queues every other
	// search behind it; the variant's (provider, provider id) uniqueness is
	// what actually settles two attaches racing for the same rendition.
	mu sync.Mutex

	// background bounds how many songs are being matched against the other
	// platforms at once, so attaching a playlist cannot become a hundred
	// simultaneous provider searches.
	background chan struct{}

	// looseTried is when each song last went through every other wording and
	// came up empty. The prefetcher asks again for a song with no source every
	// few minutes, and a song no wording finds would otherwise be a dozen more
	// searches each time - enough for a platform to start refusing them.
	looseMu    sync.Mutex
	looseTried map[uuid.UUID]time.Time
}

// looseRetryAfter is how long a song the other wordings found nothing for is
// left before they are tried again. The plain search still runs every time.
const looseRetryAfter = 6 * time.Hour

func (m *Matcher) looseRecentlyTried(trackID uuid.UUID) bool {
	m.looseMu.Lock()
	defer m.looseMu.Unlock()
	at, ok := m.looseTried[trackID]
	return ok && time.Since(at) < looseRetryAfter
}

func (m *Matcher) noteLooseTried(trackID uuid.UUID) {
	m.looseMu.Lock()
	defer m.looseMu.Unlock()
	if m.looseTried == nil {
		m.looseTried = map[uuid.UUID]time.Time{}
	}
	// Old marks go as new ones come, so the map is only ever the recent ones.
	for id, at := range m.looseTried {
		if time.Since(at) >= looseRetryAfter {
			delete(m.looseTried, id)
		}
	}
	m.looseTried[trackID] = time.Now()
}

// New returns a matcher using the given score threshold.
func New(db Store, providers *provider.Registry, threshold float64, logger *slog.Logger) *Matcher {
	if logger == nil {
		logger = slog.Default()
	}
	return &Matcher{
		db:         db,
		providers:  providers,
		threshold:  threshold,
		logger:     logger,
		background: make(chan struct{}, backgroundSlots),
	}
}

// Attach finds or creates the canonical track for a provider hit and stores
// the hit as a variant of it.
//
// The caller is answered with that one rendition and the other platforms are
// looked for behind the answer: attaching is a person waiting on the song they
// picked, and a search result that costs a dozen provider round trips is a
// search result that feels broken.
func (m *Matcher) Attach(ctx context.Context, providerName string, hit provider.Track) (*store.Track, *store.Variant, error) {
	track, variant, err := m.attach(ctx, providerName, hit)
	if err != nil {
		return nil, nil, err
	}
	if track != nil {
		m.matchTheRest(ctx, track.ID)
	}
	return track, variant, nil
}

// attach finds or creates the canonical track for a hit and stores it as a
// variant. The library is read outside the attach mutex: the candidate search
// is a scan of every track, and holding the lock across it queued every other
// search, import and room resolve behind one slow match. Only the writes take
// the lock, and the rendition's own (provider, provider id) uniqueness is what
// settles two attaches arriving for the same one.
func (m *Matcher) attach(ctx context.Context, providerName string, hit provider.Track) (*store.Track, *store.Variant, error) {
	if track, variant, ok, err := m.knownRendition(ctx, providerName, hit.ProviderTrackID); err != nil {
		return nil, nil, err
	} else if ok {
		m.learn(ctx, track, variant, hit)
		return track, variant, nil
	}

	match, err := m.findTrack(ctx, hit)
	if err != nil {
		return nil, nil, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	return m.attachFound(ctx, providerName, hit, match)
}

// attachFound stores a hit as a variant of match, or of a new canonical track
// when match is nil. The caller holds the attach mutex; the re-check inside it
// is what catches an attach that stored this rendition - or the track it
// belongs to - while the caller was reading the library.
func (m *Matcher) attachFound(ctx context.Context, providerName string, hit provider.Track, match *store.Track) (*store.Track, *store.Variant, error) {
	if track, variant, ok, err := m.knownRendition(ctx, providerName, hit.ProviderTrackID); err != nil {
		return nil, nil, err
	} else if ok {
		m.learn(ctx, track, variant, hit)
		return track, variant, nil
	}

	if match == nil {
		// A scan that found nothing is what a brand new recording looks like,
		// and also what two attaches of one recording racing each other look
		// like. Creating the canonical row must not be a guess, so the scan is
		// repeated under the lock; that is the only step this lock still
		// guards, and it is paid only where a row is about to be created.
		again, err := m.findTrack(ctx, hit)
		if err != nil {
			return nil, nil, err
		}
		match = again
	}

	track := match
	if track == nil {
		track = &store.Track{Title: hit.Title, DurationMs: hit.DurationMs}
		if err := m.db.CreateTrack(ctx, track); err != nil {
			return nil, nil, err
		}
		if len(hit.Artists) > 0 {
			if err := m.db.SetTrackArtists(ctx, track.ID, hit.Artists); err != nil {
				return nil, nil, err
			}
		}
		if hit.Album != "" {
			if err := m.db.SetTrackAlbums(ctx, track.ID, []string{hit.Album}); err != nil {
				return nil, nil, err
			}
		}
		m.logger.Debug("created canonical track", "track", track.ID, "title", hit.Title, "provider", providerName)
	}

	variant := &store.Variant{
		TrackID:         track.ID,
		Provider:        providerName,
		ProviderTrackID: hit.ProviderTrackID,
		Title:           hit.Title,
		Artists:         hit.Artists,
		Album:           hit.Album,
		DurationMs:      hit.DurationMs,
		Downloadable:    m.canDownload(providerName),
		ISRC:            hit.ISRC,
	}
	if err := m.db.CreateVariant(ctx, variant); err != nil {
		if errors.Is(err, store.ErrConflict) {
			// Another attach won the race; use its variant.
			if existing, lookupErr := m.db.VariantByProviderTrack(ctx, providerName, hit.ProviderTrackID); lookupErr == nil {
				return track, existing, nil
			}
		}
		return nil, nil, err
	}

	m.learn(ctx, track, variant, hit)
	return track, variant, nil
}

// knownRendition returns the track and variant of a (provider, provider track)
// pair already stored, or ok=false when there is none. It only reads, so a
// caller can ask before deciding whether the lock is worth taking.
func (m *Matcher) knownRendition(ctx context.Context, providerName, providerTrackID string) (*store.Track, *store.Variant, bool, error) {
	existing, err := m.db.VariantByProviderTrack(ctx, providerName, providerTrackID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, nil, false, nil
		}
		return nil, nil, false, err
	}
	track, err := m.db.Track(ctx, existing.TrackID)
	if err != nil {
		return nil, nil, false, err
	}
	return track, existing, true, nil
}

// learn records what a hit teaches the canonical track and its rendition, and
// refreshes the structs the caller receives so a response never reads a stale
// row.
func (m *Matcher) learn(ctx context.Context, track *store.Track, variant *store.Variant, hit provider.Track) {
	if hit.DurationMs > 0 && track.DurationMs == 0 {
		if err := m.db.SetTrackDuration(ctx, track.ID, hit.DurationMs); err != nil {
			m.logger.Warn("match: set track duration", "track", track.ID, "error", err)
		}
		track.DurationMs = hit.DurationMs
	}
	if hit.ArtworkURL == "" {
		return
	}
	if track.ArtworkURL == "" {
		if err := m.db.SetTrackArtwork(ctx, track.ID, hit.ArtworkURL); err != nil {
			m.logger.Warn("match: set track artwork", "track", track.ID, "error", err)
		} else {
			track.ArtworkURL = hit.ArtworkURL
		}
	}
	if err := m.db.SetVariantArtwork(ctx, variant.ID, hit.ArtworkURL); err != nil {
		m.logger.Warn("match: set variant artwork", "variant", variant.ID, "error", err)
	}
}

// AttachToTrack stores a hit as a variant of exactly the given track. Unlike
// Attach it never matches the hit against the library: the caller picked this
// track deliberately. The write is idempotent for the same (provider,
// providerTrackId), so posting the same pick twice returns the variant already
// stored. An unregistered provider is ErrUnknownProvider.
// AttachToTrack stores a provider hit as a variant of an existing track, and
// looks for the other platforms behind the answer, as Attach does.
func (m *Matcher) AttachToTrack(ctx context.Context, trackID uuid.UUID, providerName string, hit provider.Track) (*store.Track, *store.Variant, error) {
	track, variant, err := m.attachToTrack(ctx, trackID, providerName, hit)
	if err != nil {
		return nil, nil, err
	}
	m.matchTheRest(ctx, trackID)
	return track, variant, nil
}

func (m *Matcher) attachToTrack(ctx context.Context, trackID uuid.UUID, providerName string, hit provider.Track) (*store.Track, *store.Variant, error) {
	p, ok := m.providers.Get(providerName)
	if !ok {
		return nil, nil, ErrUnknownProvider
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	track, err := m.db.Track(ctx, trackID)
	if err != nil {
		return nil, nil, err
	}
	if existing, err := m.db.VariantByProviderTrack(ctx, providerName, hit.ProviderTrackID); err == nil {
		if existing.TrackID != track.ID {
			// The rendition somebody picked is already a variant of another row
			// for the same recording: this library holds that song twice. The
			// pick was made for this song, so the two are joined - the same
			// thing resolution does when it finds the same situation.
			if err := m.db.MergeTracks(ctx, track.ID, existing.TrackID); err != nil {
				return nil, nil, err
			}
			kept, err := m.db.Track(ctx, track.ID)
			if err != nil {
				return nil, nil, err
			}
			// The merge re-pointed the variant, so the copy in hand is stale.
			moved, err := m.db.VariantByProviderTrack(ctx, providerName, hit.ProviderTrackID)
			if err != nil {
				return nil, nil, err
			}
			return kept, moved, nil
		}
		m.learn(ctx, track, existing, hit)
		return track, existing, nil
	} else if !errors.Is(err, store.ErrNotFound) {
		return nil, nil, err
	}

	// Fill the credits the track never had, so the pick leaves no empty row
	// behind; what the track already knows is never clobbered.
	if len(hit.Artists) > 0 {
		artists, err := m.db.TrackArtists(ctx, track.ID)
		if err != nil {
			return nil, nil, err
		}
		if len(artists) == 0 {
			if err := m.db.SetTrackArtists(ctx, track.ID, hit.Artists); err != nil {
				return nil, nil, err
			}
		}
	}
	if hit.Album != "" {
		albums, err := m.db.TrackAlbums(ctx, track.ID)
		if err != nil {
			return nil, nil, err
		}
		if len(albums) == 0 {
			if err := m.db.SetTrackAlbums(ctx, track.ID, []string{hit.Album}); err != nil {
				return nil, nil, err
			}
		}
	}

	variant := &store.Variant{
		TrackID:         track.ID,
		Provider:        providerName,
		ProviderTrackID: hit.ProviderTrackID,
		Title:           hit.Title,
		Artists:         hit.Artists,
		Album:           hit.Album,
		DurationMs:      hit.DurationMs,
		Downloadable:    p.Capabilities().Download,
		ISRC:            hit.ISRC,
	}
	if err := m.db.CreateVariant(ctx, variant); err != nil {
		if errors.Is(err, store.ErrConflict) {
			// Another attach won the race; use its variant.
			if existing, lookupErr := m.db.VariantByProviderTrack(ctx, providerName, hit.ProviderTrackID); lookupErr == nil {
				return track, existing, nil
			}
		}
		return nil, nil, err
	}

	m.learn(ctx, track, variant, hit)
	return track, variant, nil
}

// matchTheRest looks for a track on the providers that have no rendition of it
// yet, and attaches what it finds, without the caller waiting for it.
//
// What this is for: a song attached from a search has one rendition - the one
// the provider it was found on gave - so when that file will not fetch there is
// nothing else to play and the song is skipped. The other platforms' renditions
// are what make the second attempt possible, and finding them is not worth
// making somebody wait for.
func (m *Matcher) matchTheRest(ctx context.Context, trackID uuid.UUID) {
	if m.background == nil {
		return
	}
	go func() {
		// The request that attached this song is answered the moment it
		// returns, so its cancellation must not reach this work.
		// Nobody is waiting on it: a platform that rations its requests keeps
		// its allowance for what people ask for.
		ctx, cancel := context.WithTimeout(provider.Background(context.WithoutCancel(ctx)), BackgroundMatchTimeout)
		defer cancel()
		select {
		case m.background <- struct{}{}:
		case <-ctx.Done():
			return
		}
		defer func() { <-m.background }()
		m.matchRest(ctx, trackID)
	}()
}

// matchRest is the body of matchTheRest, with the slot already held.
func (m *Matcher) matchRest(ctx context.Context, trackID uuid.UUID) {
	track, err := m.db.Track(ctx, trackID)
	if err != nil {
		m.logger.Warn("match: background match found no track", "track", trackID, "error", err)
		return
	}
	variants, err := m.db.VariantsForTrack(ctx, trackID)
	if err != nil {
		return
	}
	artists, err := m.db.TrackArtists(ctx, trackID)
	if err != nil {
		return
	}
	albums, err := m.db.TrackAlbums(ctx, trackID)
	if err != nil {
		return
	}

	known := make(map[string]bool, len(variants))
	want := Candidate{Title: track.Title, Artists: artistNames(artists), DurationMs: track.DurationMs}
	if len(albums) > 0 {
		want.Album = albums[0].Title
	}
	for _, variant := range variants {
		known[variant.Provider] = true
		if want.ISRC == "" && variant.ISRC != "" {
			want.ISRC = variant.ISRC
		}
	}
	query := strings.TrimSpace(track.Title + " " + strings.Join(want.Artists, " "))
	if query == "" {
		return
	}

	for _, p := range m.providers.All() {
		if ctx.Err() != nil {
			return
		}
		// A platform that already has a rendition of this song has nothing to
		// add. One that cannot hand a file over still has the song's details
		// - an ISRC, its album, its artwork - when it searches (Spotify):
		// those are what match the song elsewhere, so it is asked too.
		if known[p.Name()] || !(p.Capabilities().Download || p.Capabilities().Search) {
			continue
		}
		best, score, _ := m.searchFor(ctx, p, want, query, trackID)
		if best == nil || score < m.threshold {
			m.logger.Debug("match: no background candidate above threshold",
				"provider", p.Name(), "track", trackID, "score", score)
			continue
		}
		if _, _, err := m.attachToTrack(ctx, trackID, p.Name(), *best); err != nil {
			m.logger.Warn("match: could not attach a background rendition",
				"provider", p.Name(), "track", trackID, "error", err)
			continue
		}
		m.logger.Info("matched another rendition in the background",
			"track", trackID, "provider", p.Name(), "match_score", score)
	}
}

// ScanProvider looks for a song on one platform and attaches what it finds,
// reporting whether it did. It is the library sweep's question to a platform
// that came after the song: a song found before Spotify was here has never
// been asked about there. A platform that cannot search, or one that already
// has a rendition of the song, has nothing to add.
func (m *Matcher) ScanProvider(ctx context.Context, trackID uuid.UUID, providerName string) (bool, error) {
	p, ok := m.providers.Get(providerName)
	if !ok {
		return false, ErrUnknownProvider
	}
	if !p.Capabilities().Search {
		return false, nil
	}
	track, err := m.db.Track(ctx, trackID)
	if err != nil {
		return false, err
	}
	variants, err := m.db.VariantsForTrack(ctx, trackID)
	if err != nil {
		return false, err
	}
	artists, err := m.db.TrackArtists(ctx, trackID)
	if err != nil {
		return false, err
	}
	albums, err := m.db.TrackAlbums(ctx, trackID)
	if err != nil {
		return false, err
	}
	want := Candidate{Title: track.Title, Artists: artistNames(artists), DurationMs: track.DurationMs}
	if len(albums) > 0 {
		want.Album = albums[0].Title
	}
	for _, variant := range variants {
		if variant.Provider == providerName {
			return false, nil
		}
		if want.ISRC == "" && variant.ISRC != "" {
			want.ISRC = variant.ISRC
		}
	}
	query := strings.TrimSpace(track.Title + " " + strings.Join(want.Artists, " "))
	if query == "" {
		return false, nil
	}
	best, score, _ := m.searchFor(ctx, p, want, query, trackID)
	if best == nil || score < m.threshold {
		return false, nil
	}
	if _, _, err := m.attachToTrack(ctx, trackID, providerName, *best); err != nil {
		return false, err
	}
	m.logger.Info("found a song on a platform that came after it",
		"track", trackID, "provider", providerName, "match_score", score)
	return true, nil
}

// searchFor asks one provider for a recording and returns its best candidate,
// with the title alone as the second half of the search.
//
// Every hit either query turned up is handed back too, with its place in its
// answer, for the loose look a song gets when nothing here scored well enough.
func (m *Matcher) searchFor(ctx context.Context, p provider.Provider, want Candidate, query string, trackID uuid.UUID) (*provider.Track, float64, []hitFrom) {
	searchCtx, cancel := context.WithTimeout(ctx, SearchTimeout)
	hits, err := p.Search(searchCtx, query, provider.SearchOpts{Limit: resolveLimit})
	cancel()
	if err != nil {
		m.logger.Warn("match: search failed", "provider", p.Name(), "track", trackID, "error", err)
		return nil, 0, nil
	}
	aliases := m.aliasesFor(ctx, want.Artists)
	hits = applyAliases(p.Name(), hits, aliases)
	pool := hitsFrom(p, hits)
	best, bestScore := bestHit(want, hits)
	if best == nil || bestScore < m.threshold {
		// One query can miss what another finds. The title alone is the other
		// half of this search: credits are what providers spell differently,
		// and a query carrying them can push the right answer out of the ten
		// hits entirely. Asked only when the first found nothing, so a search
		// that works costs exactly what it did.
		if plain := strings.TrimSpace(want.Title); plain != "" && plain != query {
			moreCtx, moreCancel := context.WithTimeout(ctx, SearchTimeout)
			more, moreErr := p.Search(moreCtx, plain, provider.SearchOpts{Limit: resolveLimit})
			moreCancel()
			if moreErr != nil {
				m.logger.Warn("match: search failed", "provider", p.Name(), "track", trackID, "error", moreErr)
			} else {
				more = applyAliases(p.Name(), more, aliases)
				pool = append(pool, hitsFrom(p, more)...)
				if better, betterScore := bestHit(want, more); better != nil && betterScore > bestScore {
					best, bestScore = better, betterScore
				}
			}
		}
	}
	return best, bestScore, pool
}

// hitFrom is one search hit with the provider that gave it and its place in
// that provider's answer.
type hitFrom struct {
	provider provider.Provider
	track    provider.Track
	rank     int
}

func hitsFrom(p provider.Provider, hits []provider.Track) []hitFrom {
	out := make([]hitFrom, 0, len(hits))
	for i, hit := range hits {
		out = append(out, hitFrom{provider: p, track: hit, rank: i})
	}
	return out
}

// findTrack looks for the canonical track a hit belongs to, or nil.
func (m *Matcher) findTrack(ctx context.Context, hit provider.Track) (*store.Track, error) {
	if strings.TrimSpace(hit.ISRC) != "" {
		track, err := m.db.TrackByISRC(ctx, hit.ISRC)
		if err == nil {
			return track, nil
		}
		if !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
	}

	candidates, err := m.db.CandidateTracks(ctx, hit.DurationMs, DurationToleranceMs, 0)
	if err != nil {
		return nil, err
	}

	shapes, err := m.shapes(ctx, candidates)
	if err != nil {
		return nil, err
	}

	var (
		best      *store.Track
		bestScore float64
	)
	want := Candidate{
		Title:      hit.Title,
		Artists:    hit.Artists,
		Album:      hit.Album,
		DurationMs: hit.DurationMs,
		ISRC:       hit.ISRC,
	}
	// The hit is the same for every candidate, so its keys are worked out once.
	wantKeys := keysOf(want)
	for i := range candidates {
		candidate := &candidates[i]
		// Score is symmetric; candidate first keeps the comparison the way it
		// read before.
		score := keysOf(shapes[candidate.ID]).score(wantKeys)
		if score > bestScore {
			best, bestScore = candidate, score
		}
	}
	if best == nil || bestScore < m.threshold {
		if best != nil {
			m.logger.Debug("closest candidate below threshold",
				"title", hit.Title, "candidate", best.Title, "score", bestScore, "threshold", m.threshold)
		}
		return nil, nil
	}
	return best, nil
}

// shapes loads the comparison signals of many canonical tracks at once. It is
// shape for a whole candidate set: the artists and albums of every candidate in
// two queries rather than two per candidate, which is what a scorer that walks
// hundreds of candidates needs.
func (m *Matcher) shapes(ctx context.Context, tracks []store.Track) (map[uuid.UUID]Candidate, error) {
	ids := make([]uuid.UUID, 0, len(tracks))
	for i := range tracks {
		ids = append(ids, tracks[i].ID)
	}
	artists, err := m.db.TrackArtistsFor(ctx, ids)
	if err != nil {
		return nil, err
	}
	albums, err := m.db.TrackAlbumsFor(ctx, ids)
	if err != nil {
		return nil, err
	}

	out := make(map[uuid.UUID]Candidate, len(tracks))
	for i := range tracks {
		track := &tracks[i]
		shape := Candidate{
			Title:      track.Title,
			Artists:    artistNames(artists[track.ID]),
			DurationMs: track.DurationMs,
		}
		if list := albums[track.ID]; len(list) > 0 {
			shape.Album = list[0].Title
		}
		out[track.ID] = shape
	}
	return out, nil
}

// Adopt matches a freshly imported rendition against the existing library and
// re-points it at the canonical track it belongs to. The throwaway track the
// import created is removed once nothing points at it, so importing the same
// song twice does not leave two canonical tracks behind.
func (m *Matcher) Adopt(ctx context.Context, variantID uuid.UUID) (*store.Track, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	variant, err := m.db.Variant(ctx, variantID)
	if err != nil {
		return nil, err
	}
	track, err := m.db.Track(ctx, variant.TrackID)
	if err != nil {
		return nil, err
	}

	candidates, err := m.db.CandidateTracks(ctx, variant.DurationMs, DurationToleranceMs, 0)
	if err != nil {
		return nil, err
	}

	want := Candidate{
		Title:      variant.Title,
		Artists:    variant.Artists,
		Album:      variant.Album,
		DurationMs: variant.DurationMs,
		ISRC:       variant.ISRC,
	}

	shapes, err := m.shapes(ctx, candidates)
	if err != nil {
		return nil, err
	}

	wantKeys := keysOf(want)
	var (
		best      *store.Track
		bestScore float64
	)
	for i := range candidates {
		candidate := &candidates[i]
		if candidate.ID == track.ID {
			continue
		}
		score := keysOf(shapes[candidate.ID]).score(wantKeys)
		if score > bestScore {
			best, bestScore = candidate, score
		}
	}
	if best == nil || bestScore < m.threshold {
		return track, nil
	}

	if err := m.db.SetVariantTrack(ctx, variant.ID, best.ID); err != nil {
		return nil, err
	}
	// The canonical track learns whatever its first rendition could not tell it.
	if artists, err := m.db.TrackArtists(ctx, best.ID); err == nil && len(artists) == 0 && len(variant.Artists) > 0 {
		if err := m.db.SetTrackArtists(ctx, best.ID, variant.Artists); err != nil {
			return nil, err
		}
	}
	if albums, err := m.db.TrackAlbums(ctx, best.ID); err == nil && len(albums) == 0 && variant.Album != "" {
		if err := m.db.SetTrackAlbums(ctx, best.ID, []string{variant.Album}); err != nil {
			return nil, err
		}
	}
	if best.DurationMs == 0 && variant.DurationMs > 0 {
		if err := m.db.SetTrackDuration(ctx, best.ID, variant.DurationMs); err != nil {
			m.logger.Warn("match: set track duration", "track", best.ID, "error", err)
		}
	}
	if err := m.db.DeleteTrack(ctx, track.ID); err != nil && !errors.Is(err, store.ErrConflict) {
		return nil, err
	}

	m.logger.Info("adopted imported rendition",
		"track", best.ID, "variant", variant.ID, "score", bestScore)
	return m.db.Track(ctx, best.ID)
}

// Group merges a fan-out search into canonical tracks, persisting every hit as
// a variant. Provider order is preserved: the first group encountered wins.
func (m *Matcher) Group(ctx context.Context, results []provider.Result) ([]Group, error) {
	var (
		groups []Group
		index  = make(map[uuid.UUID]int)
	)
	for _, result := range results {
		if result.Err != nil || len(result.Tracks) == 0 {
			continue
		}
		for _, hit := range result.Tracks {
			track, variant, err := m.Attach(ctx, result.Provider, hit)
			if err != nil {
				return nil, fmt.Errorf("match %s/%s: %w", result.Provider, hit.ProviderTrackID, err)
			}
			i, seen := index[track.ID]
			if !seen {
				groups = append(groups, Group{Track: *track})
				i = len(groups) - 1
				index[track.ID] = i
			}
			groups[i].Variants = append(groups[i].Variants, *variant)
		}
	}
	return groups, nil
}

// ResolveResult is what resolving a track came to.
type ResolveResult struct {
	Variants []store.Variant
	// Loose is true when the rendition attached was a loose match: the track
	// is marked unverified, and somebody is to be asked whether it is right.
	Loose bool
	// Suggestion is a loose candidate that could not be attached because its
	// rendition is already another song in this library. Attaching it would
	// join the two for good, which is a person's call: it is offered instead.
	Suggestion *Suggestion
}

// Suggestion is a rendition somebody could confirm as a track's source.
type Suggestion struct {
	Provider  string
	Track     provider.Track
	VariantID uuid.UUID
}

// Resolve makes sure a track has at least one downloadable variant. When all
// it has is metadata-only renditions (Spotify), a matching rendition is
// searched for on the downloadable providers and attached.
func (m *Matcher) Resolve(ctx context.Context, trackID uuid.UUID) ([]store.Variant, error) {
	result, err := m.ResolveDetail(ctx, trackID)
	return result.Variants, err
}

// ResolveDetail is Resolve, saying how the source was found: strictly, by a
// loose match (see loose.go), or not at all but with a suggestion.
func (m *Matcher) ResolveDetail(ctx context.Context, trackID uuid.UUID) (ResolveResult, error) {
	variants, err := m.db.VariantsForTrack(ctx, trackID)
	if err != nil {
		return ResolveResult{}, err
	}
	if hasDownloadable(variants) {
		return ResolveResult{Variants: variants}, nil
	}

	track, err := m.db.Track(ctx, trackID)
	if err != nil {
		return ResolveResult{}, err
	}
	artists, err := m.db.TrackArtists(ctx, trackID)
	if err != nil {
		return ResolveResult{}, err
	}
	albums, err := m.db.TrackAlbums(ctx, trackID)
	if err != nil {
		return ResolveResult{}, err
	}

	want := Candidate{Title: track.Title, Artists: artistNames(artists), DurationMs: track.DurationMs}
	if len(albums) > 0 {
		want.Album = albums[0].Title
	}
	// An ISRC from any existing rendition makes the search conclusive.
	for _, variant := range variants {
		if variant.ISRC != "" {
			want.ISRC = variant.ISRC
			break
		}
	}

	query := strings.TrimSpace(track.Title + " " + strings.Join(want.Artists, " "))

	// Whether any provider offered a candidate worth attaching at all. Two very
	// different outcomes end up in the same place below - a search that found
	// nothing above the threshold, and an attach that landed on another track
	// row - and reporting the second for both sent a reader looking for
	// duplicate tracks that were never there.
	found := false
	// Every hit the strict searches turned up, for the loose look below.
	var pool []hitFrom

	for _, p := range m.providers.All() {
		if !p.Capabilities().Download {
			continue
		}
		// Searching is slow: it happens without the lock so other matches are
		// not blocked behind a network round trip.
		best, bestScore, hits := m.searchFor(ctx, p, want, query, trackID)
		pool = append(pool, hits...)
		if best == nil || bestScore < m.threshold {
			// The title search found nothing sure. The record the song is
			// from is the other way in: a soundtrack's or a compilation's
			// tracklist names its songs its own way, but it is that record.
			albumHits := m.albumTracks(ctx, p, want, trackID)
			pool = append(pool, albumHits...)
			if better, betterScore := bestHit(want, tracksOf(albumHits)); better != nil && betterScore > bestScore {
				best, bestScore = better, betterScore
			}
		}
		if best == nil || bestScore < m.threshold {
			m.logger.Debug("match: no resolution candidate above threshold",
				"provider", p.Name(), "track", trackID, "score", bestScore)
			continue
		}
		found = true

		// The library scan is a read; it happens before the lock so another
		// match is not queued behind it.
		match, err := m.findTrack(ctx, *best)
		if err != nil {
			return ResolveResult{}, err
		}

		m.mu.Lock()
		current, err := m.db.VariantsForTrack(ctx, trackID)
		if err != nil {
			m.mu.Unlock()
			return ResolveResult{}, err
		}
		if hasDownloadable(current) {
			// Somebody else resolved it while we were searching.
			m.mu.Unlock()
			return ResolveResult{Variants: current}, nil
		}
		other, _, attachErr := m.attachFound(ctx, p.Name(), *best, match)
		m.mu.Unlock()
		if attachErr != nil {
			return ResolveResult{}, attachErr
		}
		if other != nil && other.ID != trackID {
			// The rendition is already a variant of another canonical track:
			// this library holds the same recording twice, and the copy being
			// resolved is the one without a source. Joining them is what makes
			// it playable - the matcher has just said they are the same
			// recording, by the same score that picked the hit.
			if err := m.db.MergeTracks(ctx, trackID, other.ID); err != nil {
				m.logger.Warn("match: could not join duplicate tracks",
					"track", trackID, "other", other.ID, "error", err)
			} else {
				m.logger.Info("joined duplicate tracks",
					"kept", trackID, "dropped", other.ID, "provider", p.Name(), "match_score", bestScore)
			}
		}
		m.logger.Info("matched a rendition for a track with no source",
			"track", trackID, "provider", p.Name(), "match_score", bestScore)
		break
	}

	result := ResolveResult{}
	if !found {
		// Nothing scored well enough to be sure of: the second, looser look.
		result, err = m.resolveLoose(ctx, trackID, track, want, pool)
		if err != nil {
			return ResolveResult{}, err
		}
	}

	variants, err = m.db.VariantsForTrack(ctx, trackID)
	if err != nil {
		return ResolveResult{}, err
	}
	result.Variants = variants
	if !hasDownloadable(variants) {
		if found {
			// The rendition that matched is already a variant of another
			// canonical track: this library holds the same recording twice, and
			// this copy is the one still without a source. Joining the two is a
			// merge, which is not this function's to do.
			m.logger.Info("track still has no source after resolving",
				"track", trackID, "hint", "the rendition is attached to another track with the same recording")
		} else {
			// Nothing to attach: no provider had a hit this track could be
			// scored against. Repeating the search for it every few minutes is
			// the same question put to the same providers, and a song that
			// cannot be sourced is worth saying out loud rather than retrying
			// for ever.
			m.logger.Info("track still has no source after resolving",
				"track", trackID, "title", track.Title, "hint", "no provider had a candidate above the match threshold")
		}
		return result, ErrNoPlayableVariant
	}
	return result, nil
}

// resolveLoose is the second look at a song the strict pass could not place.
// It asks each platform once more, by the song's core title and first credit,
// scores everything both looks turned up with LooseScore, and attaches the
// best as unverified - or, when that rendition is already another song here,
// hands it back as a suggestion rather than joining the two.
func (m *Matcher) resolveLoose(ctx context.Context, trackID uuid.UUID, track *store.Track, want Candidate, pool []hitFrom) (ResolveResult, error) {
	if CoreTitle(track.Title) == "" {
		return ResolveResult{}, nil
	}
	var learned []string
	if len(want.Artists) > 0 {
		learned = m.learnedCredits(ctx, want.Artists[0])
	}
	aliases := m.aliasesFor(ctx, want.Artists)

	// What the strict searches turned up is looked at first; then the song is
	// asked for in other words, one wording at a time, until something will do.
	var suggestion *Suggestion
	queries := looseQueries(track.Title, want.Artists, learned)
	if m.looseRecentlyTried(trackID) {
		// Asked every other way not long ago: only what the strict searches
		// turned up this time is looked at.
		queries = nil
	}
	for round := 0; round <= len(queries); round++ {
		if round > 0 {
			query := queries[round-1]
			for _, p := range m.providers.All() {
				if !p.Capabilities().Download || ctx.Err() != nil {
					continue
				}
				searchCtx, cancel := context.WithTimeout(ctx, SearchTimeout)
				hits, err := p.Search(searchCtx, query, provider.SearchOpts{Limit: resolveLimit})
				cancel()
				if err != nil {
					m.logger.Warn("match: loose search failed", "provider", p.Name(), "track", trackID, "error", err)
					continue
				}
				pool = append(pool, hitsFrom(p, applyAliases(p.Name(), hits, aliases))...)
			}
		}
		result, found, err := m.pickLoose(ctx, trackID, track, want, &pool, &suggestion)
		if err != nil || found {
			return result, err
		}
	}
	if len(queries) > 0 {
		m.noteLooseTried(trackID)
	}
	if suggestion != nil {
		m.logger.Info("a loose match is already another song here; offering it",
			"track", trackID, "title", track.Title, "provider", suggestion.Provider, "variant", suggestion.VariantID)
	}
	return ResolveResult{Suggestion: suggestion}, nil
}

// pickLoose attaches the best loose candidate in the pool that is not already
// somebody else's song, noting the best one that is as the suggestion. It
// reports whether it attached anything; the pool loses what it ruled out.
func (m *Matcher) pickLoose(ctx context.Context, trackID uuid.UUID, track *store.Track, want Candidate, poolRef *[]hitFrom, suggestion **Suggestion) (ResolveResult, bool, error) {
	pool := *poolRef
	defer func() { *poolRef = pool }()
	for len(pool) > 0 {
		best, score := bestLooseHit(want, pool)
		if best == nil {
			break
		}
		existing, err := m.db.VariantByProviderTrack(ctx, best.provider.Name(), best.track.ProviderTrackID)
		if err == nil && existing.TrackID != trackID && m.sameSong(ctx, track, want, existing.TrackID) {
			// The rendition is another copy of this very song - same title at
			// its core, same first artist - which a radio's suggestion with no
			// length could not be matched to when it came in. Joined, the copy
			// being resolved has the other's sources, as the strict pass does
			// with a duplicate.
			if err := m.db.MergeTracks(ctx, trackID, existing.TrackID); err != nil {
				m.logger.Warn("match: could not join a duplicate song", "track", trackID, "other", existing.TrackID, "error", err)
			} else {
				m.logger.Info("joined a song to its other copy here", "kept", trackID, "dropped", existing.TrackID,
					"title", track.Title, "provider", best.provider.Name())
				variants, err := m.db.VariantsForTrack(ctx, trackID)
				if err != nil {
					return ResolveResult{}, false, err
				}
				return ResolveResult{Variants: variants}, true, nil
			}
		}
		if err == nil && existing.TrackID != trackID {
			if *suggestion == nil {
				*suggestion = &Suggestion{Provider: best.provider.Name(), Track: best.track, VariantID: existing.ID}
			}
			pool = withoutHit(pool, best)
			continue
		}
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return ResolveResult{}, false, err
		}
		_, variant, err := m.attachToTrack(ctx, trackID, best.provider.Name(), best.track)
		if err != nil {
			return ResolveResult{}, false, err
		}
		if err := m.db.SetTrackUnverified(ctx, trackID, variant.ID); err != nil {
			return ResolveResult{}, false, err
		}
		if err := m.db.RecordMatchCheck(ctx, &store.MatchCheck{
			TrackID: trackID, VariantID: variant.ID, Reason: store.CheckLoose, Score: score,
			Detail: matchDetail(want, best.provider.Name(), best.track),
		}); err != nil {
			m.logger.Warn("match: could not record a loose match", "track", trackID, "error", err)
		}
		m.logger.Info("matched a rendition loosely; it is to be checked",
			"track", trackID, "title", track.Title, "provider", best.provider.Name(),
			"rendition", best.track.Title, "loose_score", score)
		return ResolveResult{Loose: true}, true, nil
	}
	return ResolveResult{}, false, nil
}

// sameSong reports whether another track here is the same song as this one by
// what can be read off both for certain: the same core title and the same
// first artist, both normalised, and - when both lengths are known - lengths
// within a few seconds, so a single version and the album cut stay two.
func (m *Matcher) sameSong(ctx context.Context, track *store.Track, want Candidate, otherID uuid.UUID) bool {
	other, err := m.db.Track(ctx, otherID)
	if err != nil || len(want.Artists) == 0 {
		return false
	}
	if track.DurationMs > 0 && other.DurationMs > 0 {
		gap := track.DurationMs - other.DurationMs
		if gap < -sameSongSlackMs || gap > sameSongSlackMs {
			return false
		}
	}
	core := CoreTitle(track.Title)
	if core == "" || core != CoreTitle(other.Title) {
		return false
	}
	artists, err := m.db.TrackArtists(ctx, otherID)
	if err != nil || len(artists) == 0 {
		return false
	}
	return NormalizeArtist(artists[0].Name) == NormalizeArtist(want.Artists[0])
}

// sameSongSlackMs is how far apart two copies of one song's lengths may be.
const sameSongSlackMs = 5000

// withoutHit is the pool with one hit taken out.
func withoutHit(pool []hitFrom, gone *hitFrom) []hitFrom {
	out := make([]hitFrom, 0, len(pool))
	for i := range pool {
		if &pool[i] == gone {
			continue
		}
		out = append(out, pool[i])
	}
	return out
}

// bestHit picks the hit most like want and answers with its own score.
//
// The provider's order breaks near-ties (rankBonus), but it is not evidence that
// two recordings are the same: the score handed back is the hit's alone, so the
// threshold the caller compares it with means what it says. Returned with the
// bonus folded in, a first result passed at 0.74 against a threshold of 0.80 -
// enough to attach "Song (Instrumental)" to "Song", and through Resolve to merge
// two tracks for good.
func bestHit(want Candidate, hits []provider.Track) (*provider.Track, float64) {
	var (
		best      *provider.Track
		bestScore float64
		bestRank  float64
	)
	wantCore := CoreTitle(want.Title)
	for i := range hits {
		hit := &hits[i]
		score := Score(want, Candidate{
			Title:      hit.Title,
			Artists:    hit.Artists,
			Album:      hit.Album,
			DurationMs: hit.DurationMs,
			ISRC:       hit.ISRC,
		})
		ranked := score + rankBonus(i) - videoPenalty(*hit) + numbersBonus(wantCore, CoreTitle(hit.Title))
		if best == nil || ranked > bestRank {
			best, bestScore, bestRank = hit, score, ranked
		}
	}
	return best, bestScore
}

// videoPenalty is what being a music video costs a hit when choosing between
// close candidates: a video's audio carries its intro and skits, and the
// platform's official audio of the same song is the better file. It moves
// only the choice, never the score the threshold is compared with.
func videoPenalty(hit provider.Track) float64 {
	if hit.Video {
		return 0.10
	}
	return 0
}

// albumTracks looks the song's record up on a platform that browses albums and
// hands back the tracklist of the best one or two that match it, each track
// carrying that album's name. Nothing when the song names no album or the
// platform cannot browse them.
func (m *Matcher) albumTracks(ctx context.Context, p provider.Provider, want Candidate, trackID uuid.UUID) []hitFrom {
	browser, ok := p.(provider.AlbumSearcher)
	if !ok || strings.TrimSpace(want.Album) == "" || !p.Capabilities().Download {
		return nil
	}
	query := CoreTitle(want.Album)
	if len(want.Artists) > 0 {
		query = strings.TrimSpace(query + " " + want.Artists[0])
	}
	searchCtx, cancel := context.WithTimeout(ctx, SearchTimeout)
	albums, err := browser.SearchAlbums(searchCtx, query, provider.SearchOpts{Limit: 5})
	cancel()
	if err != nil {
		m.logger.Warn("match: album search failed", "provider", p.Name(), "track", trackID, "error", err)
		return nil
	}
	wantAlbum := CoreTitle(want.Album)
	wantArtists := artistWords(want.Artists)
	var out []hitFrom
	opened := 0
	for _, album := range albums {
		if opened >= 2 {
			break
		}
		if looseTitle(wantAlbum, CoreTitle(album.Title)) < 0.6 {
			continue
		}
		if len(wantArtists) > 0 && len(album.Artists) > 0 && containment(wantArtists, artistWords(album.Artists)) == 0 {
			continue
		}
		opened++
		detailCtx, detailCancel := context.WithTimeout(ctx, SearchTimeout)
		detail, err := browser.Album(detailCtx, album.ProviderAlbumID)
		detailCancel()
		if err != nil || detail == nil {
			continue
		}
		aliases := m.aliasesFor(ctx, want.Artists)
		for i, track := range applyAliases(p.Name(), detail.Tracks, aliases) {
			if track.Album == "" {
				track.Album = album.Title
			}
			if len(track.Artists) == 0 {
				track.Artists = album.Artists
			}
			out = append(out, hitFrom{provider: p, track: track, rank: i})
		}
	}
	return out
}

// aliasesFor is what each platform was learned to credit these artists as, by
// platform and the credit's key, answering with the artist's own name.
func (m *Matcher) aliasesFor(ctx context.Context, artists []string) map[string]string {
	keys := make([]string, 0, len(artists))
	for _, name := range artists {
		if key := NormalizeArtist(name); key != "" {
			keys = append(keys, key)
		}
	}
	if len(keys) == 0 {
		return nil
	}
	learned, err := m.db.ArtistAliasesFor(ctx, keys)
	if err != nil || len(learned) == 0 {
		return nil
	}
	out := map[string]string{}
	for _, list := range learned {
		for _, alias := range list {
			out[alias.Provider+"\x00"+NormalizeArtist(alias.Alias)] = alias.Artist
		}
	}
	return out
}

// learnedCredits is the names the platforms were learned to credit an artist
// under, most used first: what a stubborn song is also searched by.
func (m *Matcher) learnedCredits(ctx context.Context, artist string) []string {
	key := NormalizeArtist(artist)
	if key == "" {
		return nil
	}
	learned, err := m.db.ArtistAliasesFor(ctx, []string{key})
	if err != nil {
		return nil
	}
	var out []string
	for _, alias := range learned[key] {
		out = append(out, alias.Alias)
	}
	return out
}

// applyAliases reads a platform's credits the way it was learned to mean
// them: a credit somebody confirmed stands for an artist is that artist. The
// hits are copies; the provider's own answer is left as it was.
func applyAliases(providerName string, hits []provider.Track, aliases map[string]string) []provider.Track {
	if len(aliases) == 0 {
		return hits
	}
	out := make([]provider.Track, len(hits))
	for i, hit := range hits {
		out[i] = hit
		changed := false
		credits := make([]string, len(hit.Artists))
		for j, credit := range hit.Artists {
			credits[j] = credit
			if artist, ok := aliases[providerName+"\x00"+NormalizeArtist(credit)]; ok {
				credits[j] = artist
				changed = true
			}
		}
		if changed {
			out[i].Artists = credits
		}
	}
	return out
}

// LearnFromPick remembers how a platform credits an artist, from a source a
// person picked for a song (or a loose match they confirmed): when none of the
// rendition's credits is recognisably the song's artist, its first credit -
// the channel, usually - is that artist on that platform from now on.
func (m *Matcher) LearnFromPick(ctx context.Context, trackID uuid.UUID, variant *store.Variant) {
	if variant == nil || len(variant.Artists) == 0 {
		return
	}
	artists, err := m.db.TrackArtists(ctx, trackID)
	if err != nil || len(artists) == 0 {
		return
	}
	names := artistNames(artists)
	if len(artistWords(names)) > 0 && containment(artistWords(names), artistWords(variant.Artists)) > 0 {
		// Already the artist by name: nothing to learn.
		return
	}
	credit := strings.TrimSpace(variant.Artists[0])
	if err := m.db.RecordArtistAlias(ctx, NormalizeArtist(names[0]), names[0], variant.Provider, NormalizeArtist(credit), credit); err != nil {
		m.logger.Warn("match: could not learn an artist's credit", "track", trackID, "error", err)
		return
	}
	m.logger.Info("learned how a platform credits an artist", "artist", names[0], "provider", variant.Provider, "credit", credit)
}

func tracksOf(hits []hitFrom) []provider.Track {
	out := make([]provider.Track, len(hits))
	for i := range hits {
		out[i] = hits[i].track
	}
	return out
}

// matchDetail is what a person tuning the matcher reads about one match.
func matchDetail(want Candidate, providerName string, hit provider.Track) string {
	return fmt.Sprintf("wanted %q by %s (%ds); found %q by %s (%ds) on %s",
		want.Title, strings.Join(want.Artists, ", "), want.DurationMs/1000,
		hit.Title, strings.Join(hit.Artists, ", "), hit.DurationMs/1000, providerName)
}

// rankBonus is what a provider's own order is worth.
//
// A search answers in the order the platform thinks is relevant, and this
// scoring throws that away: two candidates a hair apart are usually the same
// answer, and the one the provider put first is the better guess. The bonus is
// sized against the noise it absorbs - providers round durations to the second,
// and the duration signal is worth 0.20 across five of them - so it settles
// near-ties without ever promoting a wrong answer over a right one.
func rankBonus(index int) float64 {
	const first = 0.06
	const step = 0.03
	bonus := first - float64(index)*step
	if bonus < 0 {
		return 0
	}
	return bonus
}

func (m *Matcher) canDownload(providerName string) bool {
	p, ok := m.providers.Get(providerName)
	if !ok {
		return false
	}
	return p.Capabilities().Download
}

// HasDownloadable reports whether any variant can be fetched.
func HasDownloadable(variants []store.Variant) bool { return hasDownloadable(variants) }

func hasDownloadable(variants []store.Variant) bool {
	for _, variant := range variants {
		if variant.Downloadable {
			return true
		}
	}
	return false
}

func artistNames(artists []store.Artist) []string {
	names := make([]string, 0, len(artists))
	for _, artist := range artists {
		names = append(names, artist.Name)
	}
	return names
}

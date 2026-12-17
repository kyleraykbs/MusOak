// Package radio builds a station from a seed track.
//
// A radio is a mix, not a list: the caller chooses which providers feed it,
// each gets an even share of the station, and the songs are shuffled together. Every suggestion is
// matched into the canonical library, so the same recording never appears
// twice.
package radio

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"sort"
	"sync"

	"github.com/google/uuid"

	"github.com/kyleraykbs/MusOak/internal/match"
	"github.com/kyleraykbs/MusOak/internal/provider"
	"github.com/kyleraykbs/MusOak/internal/store"
)

// DefaultLength is how many tracks a radio holds when the caller does not say.
const DefaultLength = 25

// MaxLength bounds a radio, so a hostile request cannot ask for thousands.
const MaxLength = 200

// Errors.
var (
	// ErrNoSeed means the seed track does not exist.
	ErrNoSeed = errors.New("seed track not found")
	// ErrNoSeedVariant means no selected provider has a rendition of the seed,
	// so no station can be grown from it.
	ErrNoSeedVariant = errors.New("no selected provider has the seed track")
)

// Store is the repository slice the radio needs.
type Store interface {
	store.TrackRepo
	store.VariantRepo
}

// Service turns seeds into stations.
type Service struct {
	db        Store
	providers *provider.Registry
	matcher   *match.Matcher
	logger    *slog.Logger
	// intn picks at random; a field so a test can pick the same way twice.
	intn func(n int) int
	// ranker scores a station built from the seed's artist against the seed
	// (see SetRanker); nil keeps such a station in its source's own order.
	ranker Ranker
}

// Ranker scores candidates against a seed: 0 (nothing alike) to 1, and -1
// for one it cannot place.
type Ranker interface {
	Rank(ctx context.Context, seed provider.Track, candidates []provider.Track) ([]float64, error)
}

// SetRanker names what ranks a station built from the seed's artist. Set it
// before serving.
func (s *Service) SetRanker(r Ranker) { s.ranker = r }

// New returns a radio service.
func New(db Store, providers *provider.Registry, matcher *match.Matcher, logger *slog.Logger) *Service {
	if logger == nil {
		logger = slog.Default()
	}
	return &Service{db: db, providers: providers, matcher: matcher, logger: logger, intn: rand.IntN}
}

// Result is a generated station.
type Result struct {
	Seed      store.Track
	Providers []string
	Tracks    []store.Track
	// Errors reports per-provider failures; a provider that failed simply did
	// not contribute.
	Errors []ProviderError
	// Notes is what providers said about how they built their part of the
	// station (a song radio that fell back to the artist).
	Notes []ProviderNote
	// ArtistBased names the providers whose part was built from the seed's
	// artist rather than the song: ranked against the seed, half as many
	// kept, and given fewer turns where stations are mixed.
	ArtistBased []string
}

// ProviderNote is one provider's word on its part of a station.
type ProviderNote struct {
	Provider string
	Kind     string
	Message  string
}

// ProviderError is one provider's failure while building a radio.
type ProviderError struct {
	Provider string
	Error    string
}

// Generate builds a station from a seed track using exactly the given
// providers. An empty provider list means every registered provider that can
// build a radio.
func (s *Service) Generate(ctx context.Context, seedTrackID uuid.UUID, providers []string, length int) (*Result, error) {
	if length <= 0 {
		length = DefaultLength
	}
	if length > MaxLength {
		length = MaxLength
	}

	seed, err := s.db.Track(ctx, seedTrackID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, fmt.Errorf("%w: %s", ErrNoSeed, seedTrackID)
		}
		return nil, err
	}
	variants, err := s.db.VariantsForTrack(ctx, seedTrackID)
	if err != nil {
		return nil, err
	}

	selected := s.selectProviders(providers)
	result := &Result{Seed: *seed, Providers: selected}

	// Each provider needs its own rendition of the seed to grow a station -
	// except one that only suggests songs, which is given what the seed is.
	seeds := make(map[string]provider.Track, len(selected))
	described, describedOK := s.describe(ctx, *seed, variants)
	for _, name := range selected {
		if p, ok := s.providers.Get(name); ok && p.Capabilities().RadioFromMetadata {
			if describedOK {
				seeds[name] = described
			} else {
				result.Errors = append(result.Errors, ProviderError{
					Provider: name,
					Error:    "the seed track has no artist to ask about",
				})
			}
			continue
		}
		variant, ok := seedVariantFor(variants, name)
		if !ok {
			result.Errors = append(result.Errors, ProviderError{
				Provider: name,
				Error:    fmt.Sprintf("no %s rendition of the seed track; resolve it first", name),
			})
			continue
		}
		seeds[name] = provider.Track{
			ProviderTrackID: variant.ProviderTrackID,
			Title:           variant.Title,
			Artists:         variant.Artists,
			Album:           variant.Album,
			DurationMs:      variant.DurationMs,
			ISRC:            variant.ISRC,
		}
	}

	// Ask only the providers that have a seed, so a station is never grown
	// from silence.
	asking := make([]string, 0, len(seeds))
	for _, name := range selected {
		if _, ok := seeds[name]; ok {
			asking = append(asking, name)
		}
	}
	if len(asking) == 0 {
		return result, ErrNoSeedVariant
	}

	results := s.radioPerProvider(ctx, asking, seeds, length)
	s.keepTheClosest(ctx, results, described, length, result)
	for _, providerResult := range results {
		if providerResult.Err != nil {
			result.Errors = append(result.Errors, ProviderError{
				Provider: providerResult.Provider,
				Error:    providerResult.Err.Error(),
			})
		}
		if note := providerResult.Note; note != nil && providerResult.Err == nil && len(providerResult.Tracks) > 0 {
			result.Notes = append(result.Notes, ProviderNote{
				Provider: providerResult.Provider, Kind: note.Kind, Message: note.Message,
			})
		}
	}

	tracks, err := s.assemble(ctx, results, seed.ID, length)
	if err != nil {
		return nil, err
	}
	result.Tracks = tracks
	return result, nil
}

// radioPerProvider asks each provider for its own station from its own seed
// rendition, in parallel. The registry's fan-out takes a single seed, but every
// provider needs its own rendition id, so they are called one at a time each.
func (s *Service) radioPerProvider(ctx context.Context, names []string, seeds map[string]provider.Track, length int) []provider.Result {
	out := make([]provider.Result, len(names))
	var wg sync.WaitGroup
	for i, name := range names {
		// A station from the artist is asked for twice as many, for the
		// closest half to be kept.
		limit := length
		if p, ok := s.providers.Get(name); ok && p.Capabilities().RadioFromArtist {
			limit = min(2*length, MaxLength)
		}
		wg.Add(1)
		go func(i int, name string, limit int) {
			defer wg.Done()
			results := s.providers.Radio(ctx, []string{name}, seeds[name], limit)
			if len(results) > 0 {
				out[i] = results[0]
			}
		}(i, name, limit)
	}
	wg.Wait()
	return out
}

// assemble builds the station from the providers' suggestions: they take
// turns, each from the top of its own list (its best guesses first), so every
// provider has an even share; then the finished station is shuffled, so it
// is never one provider's song and then the next's in a pattern - "mixed
// together randomly". Matching puts every suggestion in the canonical
// library; the seed and repeats are dropped.
func (s *Service) assemble(ctx context.Context, results []provider.Result, seedTrack uuid.UUID, length int) ([]store.Track, error) {
	queues := make([][]provider.Track, 0, len(results))
	names := make([]string, 0, len(results))
	for _, providerResult := range results {
		if providerResult.Err != nil || len(providerResult.Tracks) == 0 {
			continue
		}
		queues = append(queues, providerResult.Tracks)
		names = append(names, providerResult.Provider)
	}

	var (
		tracks []store.Track
		seen   = map[uuid.UUID]bool{seedTrack: true}
	)
	for round := 0; len(tracks) < length; round++ {
		progressed := false
		for i, queue := range queues {
			if round >= len(queue) {
				continue
			}
			progressed = true
			hit := queue[round]
			track, _, err := s.matcher.Attach(ctx, names[i], hit)
			if err != nil {
				// One suggestion that will not go into the library is one song
				// fewer, not a station that never happens. A request that has
				// been called off is the exception: nothing after it will work.
				if ctx.Err() != nil {
					return nil, fmt.Errorf("radio: match %s/%s: %w", names[i], hit.ProviderTrackID, err)
				}
				s.logger.Warn("radio: a suggestion could not be matched", "provider", names[i], "track", hit.ProviderTrackID, "error", err)
				continue
			}
			if seen[track.ID] {
				continue
			}
			seen[track.ID] = true
			tracks = append(tracks, *track)
			if len(tracks) >= length {
				break
			}
		}
		if !progressed {
			break
		}
	}
	for i := len(tracks) - 1; i > 0; i-- {
		j := s.intn(i + 1)
		tracks[i], tracks[j] = tracks[j], tracks[i]
	}
	return tracks, nil
}

// keepTheClosest trims each part of a station that was built from the seed's
// artist - a provider that always does (Deezer), or one that fell back to it
// (ListenBrainz not knowing the song) - to the songs most like the seed: ranked
// by the ranker when there is one, best first, songs it cannot place after
// the ones it can, in the source's own order. Those providers are named in
// the result, for a mix to give them fewer turns.
func (s *Service) keepTheClosest(ctx context.Context, results []provider.Result, seed provider.Track, length int, result *Result) {
	// Asked for twice the songs; the closest as many as the station wanted
	// are kept. How much of a mix they make is the listener's to set (the
	// web's sliders), not a halving here.
	keep := length
	for i := range results {
		r := &results[i]
		if r.Err != nil || len(r.Tracks) == 0 {
			continue
		}
		fromArtist := r.Note != nil && r.Note.Kind == "artist"
		if p, ok := s.providers.Get(r.Provider); ok && p.Capabilities().RadioFromArtist {
			fromArtist = true
		}
		if !fromArtist {
			continue
		}
		result.ArtistBased = append(result.ArtistBased, r.Provider)
		if s.ranker != nil && len(seed.Artists) > 0 {
			scores, err := s.ranker.Rank(ctx, seed, r.Tracks)
			if err != nil {
				s.logger.Warn("radio: ranking a station from the artist", "provider", r.Provider, "error", err)
			} else if len(scores) == len(r.Tracks) {
				order := make([]int, len(r.Tracks))
				for j := range order {
					order[j] = j
				}
				sort.SliceStable(order, func(a, b int) bool { return scores[order[a]] > scores[order[b]] })
				ranked := make([]provider.Track, len(order))
				for j, at := range order {
					ranked[j] = r.Tracks[at]
				}
				r.Tracks = ranked
			}
		}
		if len(r.Tracks) > keep {
			r.Tracks = r.Tracks[:keep]
		}
	}
}

// describe is the seed as a provider that only suggests songs is told about
// it: a rendition that carries an ISRC if there is one (the strongest way to
// find the same recording elsewhere), else one that is not a video upload
// with its "(Official Video)" title, else the library's own title and
// artists. ok is false when nothing names an artist.
func (s *Service) describe(ctx context.Context, seed store.Track, variants []store.Variant) (provider.Track, bool) {
	pick := -1
	for i, v := range variants {
		if v.ISRC != "" && len(v.Artists) > 0 {
			pick = i
			break
		}
	}
	if pick < 0 {
		for i, v := range variants {
			if v.Provider != "youtube" && len(v.Artists) > 0 {
				pick = i
				break
			}
		}
	}
	described := provider.Track{Title: seed.Title, DurationMs: seed.DurationMs}
	if pick >= 0 {
		v := variants[pick]
		described.Title = v.Title
		described.Artists = v.Artists
		described.ISRC = v.ISRC
		described.Album = v.Album
	} else if artists, err := s.db.TrackArtists(ctx, seed.ID); err == nil {
		for _, artist := range artists {
			described.Artists = append(described.Artists, artist.Name)
		}
	}
	return described, len(described.Artists) > 0
}

// selectProviders keeps the requested order and drops names that cannot
// contribute, reporting them through the result.
func (s *Service) selectProviders(requested []string) []string {
	available := make([]string, 0)
	for _, p := range s.providers.All() {
		if p.Capabilities().Radio {
			available = append(available, p.Name())
		}
	}
	if len(requested) == 0 {
		return available
	}

	// Once each: every name is a station of its own - a helper process and a
	// provider call - and a list that says one provider fifty times is not
	// fifty stations.
	selected := make([]string, 0, len(requested))
	seen := make(map[string]bool, len(requested))
	for _, name := range requested {
		if seen[name] {
			continue
		}
		for _, candidate := range available {
			if candidate == name {
				seen[name] = true
				selected = append(selected, name)
				break
			}
		}
	}
	return selected
}

func seedVariantFor(variants []store.Variant, providerName string) (store.Variant, bool) {
	for _, variant := range variants {
		if variant.Provider == providerName {
			return variant, true
		}
	}
	return store.Variant{}, false
}

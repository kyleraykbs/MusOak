package listenbrainz

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/kyleraykbs/MusOak/internal/provider"
)

// Ranker scores songs by how alike their tags are to a seed's. It is what
// keeps a radio built from the seed's artist (Deezer's, or ListenBrainz's own
// fallback) to the songs that are like the seed and not merely by someone like
// its artist.
//
// Tags are MusicBrainz's crowd-sourced genres and moods - "alternative rock"
// ten times, "art rock" once - which the ListenBrainz labs hand back for a
// whole list of recordings at once, from the recording, its release group and
// its artist. A song is found by artist and title (also in one request), its
// tags weighted by count and by how close to the song they were given, and
// two songs compared by the cosine of those weights.
type Ranker struct {
	labs   string
	http   *http.Client
	logger *slog.Logger
}

// NewRanker ranks against the ListenBrainz labs; no token is needed.
func NewRanker(logger *slog.Logger) *Ranker { return NewRankerAt(defaultLabs, logger) }

// NewRankerAt ranks against another labs base URL; tests use it.
func NewRankerAt(labs string, logger *slog.Logger) *Ranker {
	if logger == nil {
		logger = slog.Default()
	}
	return &Ranker{labs: strings.TrimRight(labs, "/"), http: &http.Client{Timeout: 20 * time.Second}, logger: logger}
}

// tagSourceWeight is how much a tag says about the song by where it was
// given: on the recording itself, on its release, or on its artist.
var tagSourceWeight = map[string]float64{"recording": 1, "release-group": 0.6, "artist": 0.35}

// Rank scores each candidate against the seed, 0 (nothing alike) to 1. A
// candidate it cannot place - not found, or with no tags - scores -1. A seed
// with no tags of its own (a song from last year often has none) is profiled
// by the tags of its artist's songs among the candidates; with none of those
// either, every candidate scores -1.
func (r *Ranker) Rank(ctx context.Context, seed provider.Track, candidates []provider.Track) ([]float64, error) {
	scores := make([]float64, len(candidates))
	for i := range scores {
		scores[i] = -1
	}
	if len(candidates) == 0 || len(seed.Artists) == 0 {
		return scores, nil
	}
	// Look every song up at once: the seed under each of its title forms
	// first, then the candidates.
	type query struct {
		Artist string `json:"artist_credit_name"`
		Title  string `json:"recording_name"`
	}
	var queries []query
	seedForms := titleForms(seed.Title)
	for _, title := range seedForms {
		queries = append(queries, query{seed.Artists[0], title})
	}
	for _, c := range candidates {
		artist := ""
		if len(c.Artists) > 0 {
			artist = c.Artists[0]
		}
		queries = append(queries, query{artist, plainTitle(c.Title)})
	}
	var found []struct {
		Index         int    `json:"index"`
		RecordingMBID string `json:"recording_mbid"`
	}
	if err := r.post(ctx, "/acr-lookup/json", queries, &found); err != nil {
		return scores, err
	}
	mbidAt := make(map[int]string, len(found))
	for _, row := range found {
		if row.RecordingMBID != "" {
			mbidAt[row.Index] = row.RecordingMBID
		}
	}
	seedMBID := ""
	for i := range seedForms {
		if mbid := mbidAt[i]; mbid != "" {
			seedMBID = mbid
			break
		}
	}

	type lookup struct {
		MBID string `json:"recording_mbid"`
	}
	var asked []lookup
	if seedMBID != "" {
		asked = append(asked, lookup{seedMBID})
	}
	for i := range candidates {
		if mbid := mbidAt[len(seedForms)+i]; mbid != "" {
			asked = append(asked, lookup{mbid})
		}
	}
	var rows []struct {
		RecordingMBID string  `json:"recording_mbid"`
		Tag           string  `json:"tag"`
		Count         float64 `json:"tag_count"`
		Source        string  `json:"source"`
	}
	if err := r.post(ctx, "/bulk-tag-lookup/json", asked, &rows); err != nil {
		return scores, err
	}
	vectors := map[string]map[string]float64{}
	for _, row := range rows {
		weight := tagSourceWeight[row.Source]
		if weight == 0 || row.Count <= 0 || row.Tag == "" {
			continue
		}
		v := vectors[row.RecordingMBID]
		if v == nil {
			v = map[string]float64{}
			vectors[row.RecordingMBID] = v
		}
		v[strings.ToLower(row.Tag)] += weight * math.Log1p(row.Count)
	}
	seedVector := vectors[seedMBID]
	if len(seedVector) == 0 {
		// The seed's artist's own songs among the candidates stand in for it.
		seedVector = map[string]float64{}
		for i, c := range candidates {
			if len(c.Artists) == 0 || !strings.EqualFold(c.Artists[0], seed.Artists[0]) {
				continue
			}
			for tag, weight := range vectors[mbidAt[len(seedForms)+i]] {
				seedVector[tag] += weight
			}
		}
		if len(seedVector) == 0 {
			return scores, nil
		}
	}
	for i := range candidates {
		if v := vectors[mbidAt[len(seedForms)+i]]; len(v) > 0 {
			scores[i] = cosine(seedVector, v)
		}
	}
	return scores, nil
}

func cosine(a, b map[string]float64) float64 {
	var dot, na, nb float64
	for tag, x := range a {
		dot += x * b[tag]
		na += x * x
	}
	for _, y := range b {
		nb += y * y
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return dot / math.Sqrt(na*nb)
}

func (r *Ranker) post(ctx context.Context, path string, body, out any) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.labs+path, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", userAgent)
	resp, err := r.http.Do(req)
	if err != nil {
		return fmt.Errorf("listenbrainz ranker: %w", err)
	}
	defer resp.Body.Close()
	answer, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return fmt.Errorf("listenbrainz ranker: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("listenbrainz ranker: %s answered %d", path, resp.StatusCode)
	}
	return json.Unmarshal(answer, out)
}

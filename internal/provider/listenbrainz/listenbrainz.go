// Package listenbrainz suggests songs for a radio from ListenBrainz.
//
// ListenBrainz (MetaBrainz) knows which songs people listen to in the same
// sessions. A station here is a song radio: the recordings most often played
// alongside the seed recording, from its labs similarity data. When it knows
// too little about the song itself, the station is filled the way its own "LB
// Radio" builds one in artist mode: the seed's artist and the artists most
// like it, and a few of each one's most played songs, picked at random. It
// never searches and never downloads; every song it names is matched to a
// playable source like any other suggestion.
//
// The seed's artist is found through ListenBrainz's own metadata lookup, not
// MusicBrainz's search, which throttles anything without a contact address in
// its User-Agent.
package listenbrainz

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/kyleraykbs/MusOak/internal/provider"
)

// Name is the provider's registry name.
const Name = "listenbrainz"

const (
	defaultAPI  = "https://api.listenbrainz.org"
	defaultLabs = "https://labs.api.listenbrainz.org"
	// similarAlgorithm is the session-based artist similarity ListenBrainz's
	// own pages and LB Radio use.
	similarAlgorithm = "session_based_days_7500_session_300_contribution_5_threshold_10_limit_100_filter_True_skip_30"
	// neighbours is how many similar artists a station draws from, besides
	// the seed's own.
	neighbours = 8
	// popularPool is how far down each artist's most-played list a station
	// picks from: deep enough to vary, shallow enough to stay their songs
	// people know.
	popularPool = 20
	userAgent   = "MusOak/1.0"
	// apiLookupTimeout bounds the API's own metadata lookup, the last way to
	// find a seed: it has been seen to hold a connection for 40s and drop it.
	apiLookupTimeout = 8 * time.Second
)

// similarRecordingsAlgorithms are the labs' recording similarities, asked in
// turn until a station is full: the last 180 days of sessions first (a song
// from last year has no history in the long windows - "Fantastic" by King
// Princess had none in 9000 days and 70 songs in 180), then the longer ones.
var similarRecordingsAlgorithms = []string{
	"session_based_days_180_session_300_contribution_5_threshold_15_limit_50_skip_30",
	"session_based_days_7500_session_300_contribution_5_threshold_15_limit_50_skip_30",
	"session_based_listens_session_300_contribution_5_threshold_15_limit_50_skip_30",
	"session_based_days_9000_session_300_contribution_5_threshold_15_limit_50_skip_30",
}

// Provider is the ListenBrainz radio source.
type Provider struct {
	api, labs string
	token     string
	http      *http.Client
	logger    *slog.Logger
	shuffle   func(n int, swap func(i, j int))
}

// New builds the provider against ListenBrainz itself. The token is a user
// token; empty asks anonymously, which its API often turns away.
func New(token string, logger *slog.Logger) *Provider {
	return NewAt(defaultAPI, defaultLabs, token, logger)
}

// NewAt builds the provider against other base URLs; tests use it.
func NewAt(api, labs, token string, logger *slog.Logger) *Provider {
	if logger == nil {
		logger = slog.Default()
	}
	return &Provider{
		api:     strings.TrimRight(api, "/"),
		labs:    strings.TrimRight(labs, "/"),
		token:   strings.TrimSpace(token),
		http:    &http.Client{Timeout: 20 * time.Second},
		logger:  logger,
		shuffle: rand.Shuffle,
	}
}

// Name implements provider.Provider.
func (p *Provider) Name() string { return Name }

// Capabilities implements provider.Provider: a radio, from the seed's metadata.
func (p *Provider) Capabilities() provider.Caps {
	return provider.Caps{Radio: true, RadioFromMetadata: true}
}

// Search implements provider.Provider; ListenBrainz is not searched here.
func (p *Provider) Search(context.Context, string, provider.SearchOpts) ([]provider.Track, error) {
	return nil, errors.New("listenbrainz: search is not offered")
}

// Download implements provider.Provider; ListenBrainz has no audio.
func (p *Provider) Download(context.Context, string, string, provider.ProgressFunc) error {
	return errors.New("listenbrainz: downloads are not offered")
}

type popularRecording struct {
	RecordingMBID string `json:"recording_mbid"`
	RecordingName string `json:"recording_name"`
	ArtistName    string `json:"artist_name"`
	Length        int64  `json:"length"`
	ReleaseName   string `json:"release_name"`
	ReleaseMBID   string `json:"caa_release_mbid"`
	CAAID         int64  `json:"caa_id"`
}

// Radio implements provider.RadioProvider.
func (p *Provider) Radio(ctx context.Context, seed provider.Track, limit int) ([]provider.Track, error) {
	tracks, _, err := p.RadioWithNote(ctx, seed, limit)
	return tracks, err
}

// RadioWithNote implements provider.RadioNoter: a station built from the
// seed's artist rather than the song itself says so.
func (p *Provider) RadioWithNote(ctx context.Context, seed provider.Track, limit int) ([]provider.Track, *provider.RadioNote, error) {
	if limit <= 0 {
		limit = 25
	}
	if limit > 100 {
		limit = 100
	}
	artist := ""
	if len(seed.Artists) > 0 {
		artist = seed.Artists[0]
	}
	if artist == "" {
		return nil, nil, errors.New("listenbrainz radio: the seed has no artist")
	}
	seedArtist, seedRecording, err := p.lookup(ctx, artist, seed.Title)
	if err != nil {
		return nil, nil, err
	}

	var out []provider.Track
	seen := map[string]bool{seedRecording: true, songKey(artist, seed.Title): true}
	// The song radio: what people play alongside this very recording, from
	// the most recent listening first. The same song under two recordings
	// (a single and its album) counts once.
	if seedRecording != "" {
		for _, algorithm := range similarRecordingsAlgorithms {
			if len(out) >= limit || ctx.Err() != nil {
				break
			}
			similar, err := p.similarRecordings(ctx, seedRecording, algorithm)
			if err != nil {
				p.logger.Warn("listenbrainz: similar recordings", "recording", seedRecording, "error", err)
				continue
			}
			for _, rec := range similar {
				if len(out) >= limit {
					break
				}
				key := songKey(rec.ArtistName, rec.RecordingName)
				if rec.RecordingMBID == "" || rec.RecordingName == "" || seen[rec.RecordingMBID] || seen[key] {
					continue
				}
				seen[rec.RecordingMBID], seen[key] = true, true
				out = append(out, toTrack(rec))
			}
		}
		if len(out) >= limit/2 {
			return out, nil, nil
		}
	}

	// Too little about the song: its artist and the artists like it.
	artists := []string{seedArtist}
	similar, err := p.similar(ctx, seedArtist)
	if err != nil {
		p.logger.Warn("listenbrainz: similar artists", "artist", artist, "error", err)
	}
	artists = append(artists, similar...)

	// An even share from each artist, the seed's own included, so no one
	// artist is the station.
	each := (limit-len(out))/len(artists) + 1
	for _, mbid := range artists {
		if len(out) >= limit || ctx.Err() != nil {
			break
		}
		popular, err := p.popular(ctx, mbid)
		if err != nil {
			p.logger.Debug("listenbrainz: popular recordings", "artist", mbid, "error", err)
			continue
		}
		if len(popular) > popularPool {
			popular = popular[:popularPool]
		}
		p.shuffle(len(popular), func(i, j int) { popular[i], popular[j] = popular[j], popular[i] })
		taken := 0
		for _, rec := range popular {
			if taken >= each || len(out) >= limit {
				break
			}
			if rec.RecordingMBID == "" || rec.RecordingName == "" || seen[rec.RecordingMBID] {
				continue
			}
			seen[rec.RecordingMBID] = true
			out = append(out, toTrack(rec))
			taken++
		}
	}
	if len(out) == 0 {
		return nil, nil, fmt.Errorf("ListenBrainz has no listening data around %s yet", artist)
	}
	// Some or all of the station is the artist's mix, not the song's.
	songKnown := seedRecording != ""
	note := &provider.RadioNote{Kind: "artist"}
	if songKnown {
		note.Message = fmt.Sprintf("ListenBrainz knew too little about “%s”, so its picks lean on %s and similar artists.", seed.Title, artist)
	} else {
		note.Message = fmt.Sprintf("ListenBrainz doesn't know “%s”, so its picks are from %s and similar artists.", seed.Title, artist)
	}
	return out, note, nil
}

// lookup finds the seed on ListenBrainz: its first artist's MBID, and the
// recording's when MusicBrainz knows the song (so the station can be a song
// radio, and the seed is not suggested back).
//
// The labs lookups come first: they answer in well under a second, where the
// API's own metadata lookup has been seen to hold a connection for 40s and
// drop it. A song MusicBrainz does not know still has an artist it may know,
// found through one of that artist's songs. The API lookup is the last try,
// on a short leash.
func (p *Provider) lookup(ctx context.Context, artist, title string) (artistMBID, recordingMBID string, err error) {
	// The title as the provider gave it, then without its extras: "Fantastic
	// (from the series Arcane League of Legends)" is "Fantastic" to
	// MusicBrainz.
	for _, try := range titleForms(title) {
		if a, r, ok := p.acrLookup(ctx, artist, try); ok {
			return a, r, nil
		}
	}
	// The artist through any song of theirs the search knows.
	query := url.Values{"query": {strings.TrimSpace(artist + " " + title)}}
	var hits []struct {
		RecordingName    string `json:"recording_name"`
		ArtistCreditName string `json:"artist_credit_name"`
	}
	if err := p.get(ctx, p.labs+"/recording-search/json?"+query.Encode(), false, &hits); err == nil {
		for _, hit := range hits {
			if !strings.EqualFold(strings.TrimSpace(hit.ArtistCreditName), strings.TrimSpace(artist)) {
				continue
			}
			if a, r, ok := p.acrLookup(ctx, hit.ArtistCreditName, hit.RecordingName); ok {
				if sameTitle(hit.RecordingName, title) {
					return a, r, nil
				}
				return a, "", nil
			}
		}
	}

	short, cancel := context.WithTimeout(ctx, apiLookupTimeout)
	defer cancel()
	apiQuery := url.Values{"artist_name": {artist}}
	if title != "" {
		apiQuery.Set("recording_name", title)
	}
	var found struct {
		ArtistMBIDs   []string `json:"artist_mbids"`
		RecordingMBID string   `json:"recording_mbid"`
	}
	if err := p.get(short, p.api+"/1/metadata/lookup/?"+apiQuery.Encode(), true, &found); err != nil {
		return "", "", fmt.Errorf("listenbrainz radio: %q by %q is not known to ListenBrainz (%w)", title, artist, err)
	}
	if len(found.ArtistMBIDs) == 0 || found.ArtistMBIDs[0] == "" {
		return "", "", fmt.Errorf("listenbrainz radio: %q by %q is not known to ListenBrainz", title, artist)
	}
	return found.ArtistMBIDs[0], found.RecordingMBID, nil
}

// titleForms is the title to look a song up by: as given, then without the
// extras providers hang on it - "(feat. ...)", "(from ...)", "[Official
// Video]", " - Remastered 2011".
func titleForms(title string) []string {
	title = strings.TrimSpace(title)
	if title == "" {
		return nil
	}
	forms := []string{title}
	if plain := plainTitle(title); plain != "" && !strings.EqualFold(plain, title) {
		forms = append(forms, plain)
	}
	return forms
}

// plainTitle is a title without anything in brackets and without a " - "
// suffix.
func plainTitle(title string) string {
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
	return strings.Join(strings.Fields(plain), " ")
}

// sameTitle reports whether two titles name the same song, extras aside.
func sameTitle(a, b string) bool {
	return strings.EqualFold(plainTitle(a), plainTitle(b))
}

// songKey is how one song is known across recordings of it.
func songKey(artist, title string) string {
	return strings.ToLower(strings.TrimSpace(artist)) + "\x1f" + strings.ToLower(plainTitle(title))
}

// acrLookup is the labs' exact artist-credit and recording lookup.
func (p *Provider) acrLookup(ctx context.Context, artist, title string) (artistMBID, recordingMBID string, ok bool) {
	query := url.Values{"artist_credit_name": {artist}, "recording_name": {title}}
	var rows []struct {
		ArtistMBIDs   []string `json:"artist_mbids"`
		RecordingMBID string   `json:"recording_mbid"`
	}
	if err := p.get(ctx, p.labs+"/acr-lookup/json?"+query.Encode(), false, &rows); err != nil {
		return "", "", false
	}
	for _, row := range rows {
		if len(row.ArtistMBIDs) > 0 && row.ArtistMBIDs[0] != "" {
			return row.ArtistMBIDs[0], row.RecordingMBID, true
		}
	}
	return "", "", false
}

// similar is the artists most like this one, best first.
func (p *Provider) similar(ctx context.Context, artistMBID string) ([]string, error) {
	query := url.Values{"artist_mbids": {artistMBID}, "algorithm": {similarAlgorithm}}
	var rows []struct {
		ArtistMBID string `json:"artist_mbid"`
	}
	if err := p.get(ctx, p.labs+"/similar-artists/json?"+query.Encode(), false, &rows); err != nil {
		return nil, err
	}
	out := make([]string, 0, neighbours)
	for _, row := range rows {
		if row.ArtistMBID == "" || row.ArtistMBID == artistMBID {
			continue
		}
		out = append(out, row.ArtistMBID)
		if len(out) == neighbours {
			break
		}
	}
	return out, nil
}

// similarRecordings is the recordings most played alongside this one, most
// similar first. The labs answer names the artist credit where the
// popularity API names the artist; both are the line a person reads.
func (p *Provider) similarRecordings(ctx context.Context, recordingMBID, algorithm string) ([]popularRecording, error) {
	query := url.Values{"recording_mbids": {recordingMBID}, "algorithm": {algorithm}}
	var rows []struct {
		popularRecording
		ArtistCreditName string `json:"artist_credit_name"`
	}
	if err := p.get(ctx, p.labs+"/similar-recordings/json?"+query.Encode(), false, &rows); err != nil {
		return nil, err
	}
	out := make([]popularRecording, 0, len(rows))
	for _, row := range rows {
		rec := row.popularRecording
		if rec.ArtistName == "" {
			rec.ArtistName = row.ArtistCreditName
		}
		out = append(out, rec)
	}
	return out, nil
}

// popular is an artist's most played recordings, most played first.
func (p *Provider) popular(ctx context.Context, artistMBID string) ([]popularRecording, error) {
	// The API has been seen to hold a connection for half a minute: one slow
	// artist is one artist fewer, not a station that never comes.
	ctx, cancel := context.WithTimeout(ctx, apiLookupTimeout)
	defer cancel()
	var rows []popularRecording
	err := p.get(ctx, p.api+"/1/popularity/top-recordings-for-artist/"+url.PathEscape(artistMBID), true, &rows)
	return rows, err
}

func toTrack(rec popularRecording) provider.Track {
	track := provider.Track{
		ProviderTrackID: rec.RecordingMBID,
		Title:           rec.RecordingName,
		Album:           rec.ReleaseName,
		DurationMs:      rec.Length,
	}
	if rec.ArtistName != "" {
		track.Artists = []string{rec.ArtistName}
	}
	if rec.ReleaseMBID != "" && rec.CAAID != 0 {
		track.ArtworkURL = fmt.Sprintf("https://coverartarchive.org/release/%s/%d-500.jpg", rec.ReleaseMBID, rec.CAAID)
	}
	return track
}

// get reads one JSON answer. The token goes only to ListenBrainz's own API.
// A page that is not JSON is the browser check ListenBrainz puts in front of
// callers it does not recognise, and is said as such.
func (p *Provider) get(ctx context.Context, target string, authed bool, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "application/json")
	if authed && p.token != "" {
		req.Header.Set("Authorization", "Token "+p.token)
	}
	resp, err := p.http.Do(req)
	if err != nil {
		return fmt.Errorf("listenbrainz: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return fmt.Errorf("listenbrainz: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("listenbrainz: %s answered %d", req.URL.Path, resp.StatusCode)
	}
	if err := json.Unmarshal(raw, out); err != nil {
		if strings.HasPrefix(strings.TrimSpace(string(raw)), "<") {
			return errors.New("listenbrainz: turned away by its browser check (a user token gets past it)")
		}
		return fmt.Errorf("listenbrainz: %w", err)
	}
	return nil
}

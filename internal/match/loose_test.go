package match

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/kyleraykbs/MusOak/internal/provider"
	"github.com/kyleraykbs/MusOak/internal/store"
)

// The cases are YouTube Music's own answers (December 2026) for songs in a
// Spotify Christmas playlist the strict score could not place.
func TestLooseScorePlacesWhatStrictMatchingMissed(t *testing.T) {
	for _, tc := range []struct {
		name      string
		want, hit Candidate
		ok        bool
	}{
		{
			name: "a release note on the title",
			want: Candidate{Title: "A Holly Jolly Christmas - Single Version", Artists: []string{"Burl Ives"}, DurationMs: 134733},
			hit:  Candidate{Title: "A Holly Jolly Christmas", Artists: []string{"Burl Ives"}, DurationMs: 136000},
			ok:   true,
		},
		{
			name: "five seconds apart and an accented spelling",
			want: Candidate{Title: "Donde Esta Santa Claus", Artists: []string{"Augie Rios"}, DurationMs: 138626},
			hit:  Candidate{Title: "¿Dónde Está Santa Claus?", Artists: []string{"Augie Rios"}, DurationMs: 142000},
			ok:   true,
		},
		{
			name: "another recording by the same singer, half a minute longer",
			want: Candidate{Title: "Up on the House Top", Artists: []string{"Gene Autry"}, DurationMs: 97551},
			hit:  Candidate{Title: "Up on the House Top", Artists: []string{"Gene Autry"}, DurationMs: 130000},
			ok:   true,
		},
		{
			name: "a classical movement each platform words its own way",
			want: Candidate{Title: "The Nutcracker, Op. 71, TH 14, Act II: No. 14c, Var. II. Dance of the Sugar-Plum Fairy", Artists: []string{"Pyotr Ilyich Tchaikovsky"}, DurationMs: 141373},
			hit:  Candidate{Title: "The Nutcracker, Op. 71, Act 2: No. 14c, Pas de deux. Variation II. Dance of the Sugar-Plum Fairy", Artists: []string{"Sir Simon Rattle", "Berliner Philharmoniker", "Pyotr Ilyich Tchaikovsky"}, DurationMs: 146000},
			ok:   true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			score := LooseScore(tc.want, tc.hit)
			if got := score >= LooseThreshold; got != tc.ok {
				t.Fatalf("LooseScore = %.2f, accepted %v, want %v", score, got, tc.ok)
			}
		})
	}
}

// The loose look leans towards finding something: the real recording wins
// whenever it is among the hits, and a stand-in is matched (with a warning)
// only when it is all there is.
func TestLooseScorePrefersTheSongButSettlesForAStandIn(t *testing.T) {
	for _, tc := range []struct {
		name           string
		want, right    Candidate
		standIn        Candidate
		standInMatches bool
	}{
		{
			name:           "a narrated version nearly twice as long",
			want:           Candidate{Title: "You're A Mean One, Mr. Grinch", Artists: []string{"Thurl Ravenscroft"}, DurationMs: 180_266},
			right:          Candidate{Title: "You're A Mean One, Mr. Grinch", Artists: []string{"Thurl Ravenscroft"}, DurationMs: 181_000},
			standIn:        Candidate{Title: "You're A Mean One, Mr. Grinch", Artists: []string{"Thurl Ravenscroft", "Boris Karloff"}, DurationMs: 316_000},
			standInMatches: true,
		},
		{
			name:           "a karaoke track",
			want:           Candidate{Title: "A Holly Jolly Christmas", Artists: []string{"Burl Ives"}, DurationMs: 134_733},
			right:          Candidate{Title: "A Holly Jolly Christmas", Artists: []string{"Burl Ives"}, DurationMs: 136_000},
			standIn:        Candidate{Title: "A Holly Jolly Christmas (Originally Performed by Burl Ives) [Karaoke Version]", Artists: []string{"MIDIFine Systems"}, DurationMs: 136_000},
			standInMatches: false,
		},
		{
			name:           "the same song by somebody else",
			want:           Candidate{Title: "Donde Esta Santa Claus", Artists: []string{"Augie Rios"}, DurationMs: 138_626},
			right:          Candidate{Title: "¿Dónde Está Santa Claus?", Artists: []string{"Augie Rios"}, DurationMs: 142_000},
			standIn:        Candidate{Title: "¿Dónde Está Santa Claus?", Artists: []string{"Los Lobos"}, DurationMs: 140_000},
			standInMatches: true,
		},
		{
			name:           "a live take",
			want:           Candidate{Title: "White Christmas", Artists: []string{"Bing Crosby"}, DurationMs: 183_000},
			right:          Candidate{Title: "White Christmas", Artists: []string{"Bing Crosby"}, DurationMs: 183_000},
			standIn:        Candidate{Title: "White Christmas (Live)", Artists: []string{"Bing Crosby"}, DurationMs: 190_000},
			standInMatches: true,
		},
		{
			name:           "the first song of a medley",
			want:           Candidate{Title: "Happy Holiday / The Holiday Season", Artists: []string{"Andy Williams"}, DurationMs: 161_356},
			right:          Candidate{Title: "Happy Holiday / The Holiday Season", Artists: []string{"Andy Williams"}, DurationMs: 157_000},
			standIn:        Candidate{Title: "Happy Holiday", Artists: []string{"Andy Williams"}, DurationMs: 120_000},
			standInMatches: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			right, standIn := LooseScore(tc.want, tc.right), LooseScore(tc.want, tc.standIn)
			if right <= standIn {
				t.Fatalf("the song scored %.2f and the stand-in %.2f: the song must win", right, standIn)
			}
			if got := standIn >= LooseThreshold; got != tc.standInMatches {
				t.Fatalf("the stand-in alone scored %.2f: matched %v, want %v", standIn, got, tc.standInMatches)
			}
		})
	}
	// A title with too little in common is the one thing that is never a match.
	if score := LooseScore(
		Candidate{Title: "Happy Holiday / The Holiday Season", Artists: []string{"Andy Williams"}, DurationMs: 161_356},
		Candidate{Title: "Christmas Holiday", Artists: []string{"Andy Williams"}, DurationMs: 113_000},
	); score >= LooseThreshold {
		t.Fatalf("a different song scored %.2f", score)
	}
}

func TestLooseQueriesAskInOtherWords(t *testing.T) {
	got := looseQueries("Rock & Roll Christmas - Single Version", []string{"Simon & Garfunkel"}, []string{"SimonGarfunkelVEVO"})
	want := []string{
		"Rock & Roll Christmas Simon & Garfunkel",
		"Rock & Roll Christmas SimonGarfunkelVEVO",
		"Rock and Roll Christmas Simon & Garfunkel",
		"Rock & Roll Christmas Simon and Garfunkel",
		"Rock & Roll Christmas",
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("queries =\n  %q\nwant\n  %q", got, want)
	}
	medley := looseQueries("Happy Holiday / The Holiday Season", []string{"Andy Williams"}, nil)
	if len(medley) < 2 || medley[1] != "Happy Holiday Andy Williams" {
		t.Fatalf("medley queries = %q", medley)
	}
	classical := looseQueries("The Nutcracker, Op. 71: Dance of the Sugar-Plum Fairy", []string{"Tchaikovsky"}, nil)
	found := false
	for _, query := range classical {
		if query == "Dance of the Sugar-Plum Fairy Tchaikovsky" {
			found = true
		}
	}
	if !found {
		t.Fatalf("classical queries = %q", classical)
	}
}

func TestCoreTitleDropsReleaseNotes(t *testing.T) {
	for raw, want := range map[string]string{
		"A Holly Jolly Christmas - Single Version": "a holly jolly christmas",
		"Adeste Fideles - Remastered 1999":         "adeste fideles",
		"Funkytown (Single Version)":               "funkytown",
		"¿Dónde Está Santa Claus?":                 "donde esta santa claus",
		"White Christmas (Live)":                   "white christmas live",
	} {
		if got := CoreTitle(raw); got != want {
			t.Errorf("CoreTitle(%q) = %q, want %q", raw, got, want)
		}
	}
}

// A song the strict score cannot place is attached by the loose look, and the
// track says it is to be checked; one that is already another song here is
// only offered.
func TestResolveFallsBackToALooseMatchAndMarksIt(t *testing.T) {
	sp := &fakeProvider{name: "spotify", caps: provider.Caps{Search: true}}
	yt := &fakeProvider{
		name: "ytmusic",
		caps: provider.Caps{Search: true, Download: true},
		hits: []provider.Track{
			ytHit("A Holly Jolly Christmas (Karaoke Version)", "Karaoke Kings", "Karaoke", 134_000),
			ytHit("A Holly Jolly Christmas", "Burl Ives", "Have A Holly Jolly Christmas", 136_000),
		},
	}
	m, db := newTestMatcher(t, yt, sp)
	ctx := context.Background()
	track, _, err := m.Attach(ctx, "spotify", provider.Track{
		ProviderTrackID: "sp-holly",
		Title:           "A Holly Jolly Christmas - Single Version",
		Artists:         []string{"Burl Ives"},
		Album:           "Holly Jolly Singles",
		DurationMs:      134_733,
	})
	if err != nil {
		t.Fatal(err)
	}
	result, err := m.ResolveDetail(ctx, track.ID)
	if err != nil {
		t.Fatalf("ResolveDetail: %v", err)
	}
	if !result.Loose || !hasDownloadable(result.Variants) {
		t.Fatalf("result = %+v, want a loose match with something to play", result)
	}
	stored, err := db.Track(ctx, track.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !stored.Unverified() {
		t.Fatal("the track was not marked as to be checked")
	}
	var marked *store.Variant
	for i := range result.Variants {
		if result.Variants[i].ID == stored.UnverifiedVariant {
			marked = &result.Variants[i]
		}
	}
	if marked == nil || marked.Title != "A Holly Jolly Christmas" {
		t.Fatalf("marked rendition = %+v, want Burl Ives's, not the karaoke one", marked)
	}

	// Somebody says it is wrong: the rendition goes, and so does the mark.
	rejected, err := db.RejectUnverified(ctx, track.ID)
	if err != nil || rejected != marked.ID {
		t.Fatalf("RejectUnverified = %v, %v", rejected, err)
	}
	if again, _ := db.Track(ctx, track.ID); again.Unverified() {
		t.Fatal("the mark outlived the rejection")
	}
	if left, _ := db.VariantsForTrack(ctx, track.ID); hasDownloadable(left) {
		t.Fatalf("the rejected rendition is still the song's: %+v", left)
	}
}

func TestResolveOffersALooseMatchThatIsAnotherSong(t *testing.T) {
	sp := &fakeProvider{name: "spotify", caps: provider.Caps{Search: true}}
	hit := ytHit("A Holly Jolly Christmas", "Burl Ives", "Have A Holly Jolly Christmas", 136_000)
	yt := &fakeProvider{name: "ytmusic", caps: provider.Caps{Search: true, Download: true}, hits: []provider.Track{hit}}
	m, db := newTestMatcher(t, yt, sp)
	ctx := context.Background()
	// The rendition is already in the library, as its own song.
	other, existing, err := m.Attach(ctx, "ytmusic", hit)
	if err != nil {
		t.Fatal(err)
	}
	track, _, err := m.Attach(ctx, "spotify", provider.Track{
		ProviderTrackID: "sp-holly",
		Title:           "A Holly Jolly Christmas - Single Version",
		Artists:         []string{"Burl Ives"},
		Album:           "Holly Jolly Singles",
		DurationMs:      124_000,
	})
	if err != nil {
		t.Fatal(err)
	}
	if track.ID == other.ID {
		t.Skip("the strict match already joined them")
	}
	result, err := m.ResolveDetail(ctx, track.ID)
	if !errors.Is(err, ErrNoPlayableVariant) {
		t.Fatalf("err = %v, want nothing attached", err)
	}
	if result.Suggestion == nil || result.Suggestion.VariantID != existing.ID {
		t.Fatalf("suggestion = %+v, want the rendition already in the library", result.Suggestion)
	}
	if kept, _ := db.Track(ctx, other.ID); kept == nil {
		t.Fatal("the other song was joined without anybody saying so")
	}
}

// albumFake is a downloadable platform that can also browse albums.
type albumFake struct {
	*fakeProvider
	albums []provider.Album
	detail map[string]*provider.AlbumDetail
}

func (a *albumFake) SearchAlbums(context.Context, string, provider.SearchOpts) ([]provider.Album, error) {
	return a.albums, nil
}

func (a *albumFake) Album(_ context.Context, id string) (*provider.AlbumDetail, error) {
	return a.detail[id], nil
}

// A song the title search does not turn up - covers and karaoke crowd it out
// of the ten hits - is found on its record, and attached as a sure match: the
// album, the singer, the title and the length all agree.
func TestResolveFindsASongOnItsAlbum(t *testing.T) {
	sp := &fakeProvider{name: "spotify", caps: provider.Caps{Search: true}}
	onAlbum := provider.Track{ProviderTrackID: "yt-ice", Title: "Ice Dance", Artists: []string{"Danny Elfman"}, DurationMs: 182_000}
	yt := &albumFake{
		fakeProvider: &fakeProvider{name: "ytmusic", caps: provider.Caps{Search: true, Download: true}, hits: []provider.Track{
			ytHit("Ice Dance (Piano Cover)", "Piano Guy", "Covers", 150_000),
		}},
		albums: []provider.Album{{ProviderAlbumID: "alb-1", Title: "Edward Scissorhands (Original Motion Picture Soundtrack)", Artists: []string{"Danny Elfman"}}},
		detail: map[string]*provider.AlbumDetail{"alb-1": {Tracks: []provider.Track{
			{ProviderTrackID: "yt-other", Title: "Storytime", Artists: []string{"Danny Elfman"}, DurationMs: 100_000},
			onAlbum,
		}}},
	}
	m, db := newTestMatcher(t, yt, sp)
	ctx := context.Background()
	track, _, err := m.Attach(ctx, "spotify", provider.Track{
		ProviderTrackID: "sp-ice",
		Title:           "Ice Dance",
		Artists:         []string{"Danny Elfman"},
		Album:           "Edward Scissorhands (Original Motion Picture Soundtrack)",
		DurationMs:      182_400,
	})
	if err != nil {
		t.Fatal(err)
	}
	result, err := m.ResolveDetail(ctx, track.ID)
	if err != nil {
		t.Fatalf("ResolveDetail: %v (the album was not looked at)", err)
	}
	if result.Loose {
		t.Fatal("a song found on its own album was attached only loosely")
	}
	variants, _ := db.VariantsForTrack(ctx, track.ID)
	found := false
	for _, variant := range variants {
		if variant.ProviderTrackID == "yt-ice" {
			found = true
		}
	}
	if !found {
		t.Fatalf("variants = %+v, want the album's track", variants)
	}
}

// Between a music video and the record's own audio of the same song, the
// record wins.
func TestBestHitPrefersTheRecordOverItsVideo(t *testing.T) {
	want := Candidate{Title: "Song", Artists: []string{"Band"}, DurationMs: 200_000}
	video := provider.Track{ProviderTrackID: "v", Title: "Song", Artists: []string{"Band"}, DurationMs: 200_000, Video: true}
	audio := provider.Track{ProviderTrackID: "a", Title: "Song", Artists: []string{"Band"}, DurationMs: 201_000}
	best, _ := bestHit(want, []provider.Track{video, audio})
	if best == nil || best.ProviderTrackID != "a" {
		t.Fatalf("best = %+v, want the record's audio", best)
	}
}

// A source picked by hand teaches how the platform credits the artist, and
// the next song by that artist is matched with it - without narrowing the
// search: other artists' hits are scored as they always were.
func TestAHandPickTeachesHowAPlatformCreditsAnArtist(t *testing.T) {
	sp := &fakeProvider{name: "spotify", caps: provider.Caps{Search: true}}
	yt := &fakeProvider{name: "ytmusic", caps: provider.Caps{Search: true, Download: true}}
	m, db := newTestMatcher(t, yt, sp)
	ctx := context.Background()

	first, _, err := m.Attach(ctx, "spotify", provider.Track{ProviderTrackID: "sp-1", Title: "Song One", Artists: []string{"Thurl Ravenscroft"}, DurationMs: 180_000})
	if err != nil {
		t.Fatal(err)
	}
	_, picked, err := m.AttachToTrack(ctx, first.ID, "ytmusic", provider.Track{ProviderTrackID: "yt-1", Title: "Song One", Artists: []string{"DisneyMusicVEVO"}, DurationMs: 180_000})
	if err != nil {
		t.Fatal(err)
	}
	m.LearnFromPick(ctx, first.ID, picked)
	learned, err := db.ArtistAliasesFor(ctx, []string{NormalizeArtist("Thurl Ravenscroft")})
	if err != nil || len(learned[NormalizeArtist("Thurl Ravenscroft")]) != 1 {
		t.Fatalf("learned = %+v, %v", learned, err)
	}

	// The channel's upload of another of his songs now reads as his.
	aliases := m.aliasesFor(ctx, []string{"Thurl Ravenscroft"})
	hits := applyAliases("ytmusic", []provider.Track{
		{ProviderTrackID: "yt-2", Title: "Song Two", Artists: []string{"DisneyMusicVEVO"}, DurationMs: 200_000},
		{ProviderTrackID: "yt-3", Title: "Song Two", Artists: []string{"Somebody Else"}, DurationMs: 200_000},
	}, aliases)
	if hits[0].Artists[0] != "Thurl Ravenscroft" {
		t.Fatalf("the channel's credit was not read as the artist: %+v", hits[0])
	}
	if hits[1].Artists[0] != "Somebody Else" {
		t.Fatalf("another artist's hit was changed: %+v", hits[1])
	}
	// On another platform the channel means nothing yet.
	if other := applyAliases("youtube", hits[:0:0], aliases); len(other) != 0 {
		t.Fatal("unexpected hits")
	}

	// A pick already credited to the artist teaches nothing.
	second, _, _ := m.Attach(ctx, "spotify", provider.Track{ProviderTrackID: "sp-2", Title: "Song Three", Artists: []string{"Burl Ives"}, DurationMs: 120_000})
	_, plain, err := m.AttachToTrack(ctx, second.ID, "ytmusic", provider.Track{ProviderTrackID: "yt-4", Title: "Song Three", Artists: []string{"Burl Ives - Topic"}, DurationMs: 120_000})
	if err != nil {
		t.Fatal(err)
	}
	m.LearnFromPick(ctx, second.ID, plain)
	if learned, _ := db.ArtistAliasesFor(ctx, []string{NormalizeArtist("Burl Ives")}); len(learned) != 0 {
		t.Fatalf("learned an alias from a credit that was already the artist: %+v", learned)
	}
}

// Numbers in titles choose between candidates that both pass; they never stop
// one passing.
func TestNumbersInTitlesChooseTheRightMovement(t *testing.T) {
	want := Candidate{Title: "The Nutcracker, Op. 71, Act II: No. 14c, Var. II. Dance of the Sugar-Plum Fairy", Artists: []string{"Tchaikovsky"}, DurationMs: 141_000}
	wrong := provider.Track{ProviderTrackID: "b", Title: "The Nutcracker, Op. 71, Act II: No. 14b, Var. I. Dance of the Sugar-Plum Fairy", Artists: []string{"Tchaikovsky"}, DurationMs: 141_000}
	right := provider.Track{ProviderTrackID: "c", Title: "The Nutcracker, Op. 71, Act 2: No. 14c, Variation II. Dance of the Sugar-Plum Fairy", Artists: []string{"Tchaikovsky"}, DurationMs: 144_000}
	best, _ := bestLooseHit(want, []hitFrom{{track: wrong, rank: 0}, {track: right, rank: 1}})
	if best == nil || best.track.ProviderTrackID != "c" {
		t.Fatalf("best = %+v, want No. 14c", best)
	}
	// Only a candidate with other numbers: still matched.
	alone, _ := bestLooseHit(want, []hitFrom{{track: wrong, rank: 0}})
	if alone == nil {
		t.Fatal("numbers that disagree stopped the only candidate matching")
	}
	// A platform that leaves the numbers out loses nothing.
	plain := provider.Track{ProviderTrackID: "d", Title: "Dance of the Sugar-Plum Fairy", Artists: []string{"Tchaikovsky"}, DurationMs: 141_000}
	if got := numbersBonus(CoreTitle(want.Title), CoreTitle(plain.Title)); got != 0 {
		t.Fatalf("a title without numbers was moved by %.2f", got)
	}
}

// A fan upload on plain YouTube names the artist in its title and is credited
// to whoever uploaded it: the name in the title counts, so the actual
// recording beats another choir's that happens to be the right length.
func TestAnArtistNamedInAVideoTitleCounts(t *testing.T) {
	want := Candidate{Title: "Up on the House Top", Artists: []string{"Don Janse Chorale & Children's Choir"}, DurationMs: 97_551}
	upload := Candidate{Title: "Don Janse & his 60 Voice Children's Chorus - Up On the House Top", Artists: []string{"boyjohn"}, DurationMs: 95_000}
	otherChoir := Candidate{Title: "Up On the House Top", Artists: []string{"Kids Holiday Singers"}, DurationMs: 102_000}
	instrumental := Candidate{Title: "The Don Janse Children's Choir - Up on the Housetop (Instrumental)", Artists: []string{"Daniel Celano"}, DurationMs: 93_000}
	up, other, instr := LooseScore(want, upload), LooseScore(want, otherChoir), LooseScore(want, instrumental)
	if up < LooseThreshold || up <= other || up <= instr {
		t.Fatalf("the upload of the recording scored %.2f, another choir %.2f, the instrumental %.2f", up, other, instr)
	}
}

// A song a radio suggested with no length, whose only rendition is already
// another copy of the same song here - same title, same artist - is joined to
// it and plays, rather than offered and skipped ("Sucker" by Marcus King).
func TestResolveJoinsASongToItsOtherCopy(t *testing.T) {
	lb := &fakeProvider{name: "listenbrainz", caps: provider.Caps{Radio: true}}
	hit := ytHit("Sucker", "Marcus King", "Sucker", 245_000)
	yt := &fakeProvider{name: "ytmusic", caps: provider.Caps{Search: true, Download: true}, hits: []provider.Track{hit}}
	m, db := newTestMatcher(t, yt, lb)
	ctx := context.Background()
	other, _, err := m.Attach(ctx, "ytmusic", hit)
	if err != nil {
		t.Fatal(err)
	}
	track, _, err := m.Attach(ctx, "listenbrainz", provider.Track{
		ProviderTrackID: "rec-sucker", Title: "Sucker", Artists: []string{"Marcus King"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if track.ID == other.ID {
		t.Skip("matched on the way in")
	}
	result, err := m.ResolveDetail(ctx, track.ID)
	if err != nil {
		t.Fatalf("resolve: %v (suggestion %+v)", err, result.Suggestion)
	}
	variants, _ := db.VariantsForTrack(ctx, track.ID)
	if !hasDownloadable(variants) {
		t.Fatalf("the radio's copy has no playable source after resolving: %+v", variants)
	}
}

package match

import (
	"context"
	"errors"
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
		{
			name: "a narrated version nearly twice as long",
			want: Candidate{Title: "You're A Mean One, Mr. Grinch", Artists: []string{"Thurl Ravenscroft"}, DurationMs: 180266},
			hit:  Candidate{Title: "You're A Mean One, Mr. Grinch", Artists: []string{"Thurl Ravenscroft", "Boris Karloff"}, DurationMs: 316000},
		},
		{
			name: "karaoke",
			want: Candidate{Title: "A Holly Jolly Christmas", Artists: []string{"Burl Ives"}, DurationMs: 134733},
			hit:  Candidate{Title: "A Holly Jolly Christmas (Originally Performed by Burl Ives) [Karaoke Version]", Artists: []string{"MIDIFine Systems"}, DurationMs: 136000},
		},
		{
			name: "the same title by somebody else",
			want: Candidate{Title: "Donde Esta Santa Claus", Artists: []string{"Augie Rios"}, DurationMs: 138626},
			hit:  Candidate{Title: "¿Dónde Está Santa Claus?", Artists: []string{"Los Lobos"}, DurationMs: 140000},
		},
		{
			name: "a different song that shares two words",
			want: Candidate{Title: "Happy Holiday / The Holiday Season", Artists: []string{"Andy Williams"}, DurationMs: 161356},
			hit:  Candidate{Title: "Happy Holiday / I Saw Mommy Kissing Santa Claus (Medley)", Artists: []string{"Andy Williams"}, DurationMs: 151000},
		},
		{
			name: "a live take for a studio song",
			want: Candidate{Title: "White Christmas", Artists: []string{"Bing Crosby"}, DurationMs: 183000},
			hit:  Candidate{Title: "White Christmas (Live)", Artists: []string{"Bing Crosby"}, DurationMs: 190000},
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

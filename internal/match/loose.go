package match

import (
	"regexp"
	"strings"
)

// Loose matching: the second look, for a song the strict score found nothing
// for.
//
// The strict score is built to never join two different recordings, and it
// pays for that with songs it cannot place at all: a Spotify title that says
// "- Single Version" where YouTube Music does not, an album that is a
// compilation on one side and the original record on the other, a length five
// seconds apart, a classical movement whose long name each platform words its
// own way. Those are the same song to anybody listening, and leaving them with
// nothing to play is worse than playing them with a question attached.
//
// So a song the strict pass could not place is looked at again with what
// matters to a listener - the words of the title once the release notes are
// gone, somebody in the credits in common, a length in the same neighbourhood
// - and whatever this finds is attached as unverified: the client shows it
// with a warning and asks whether it is right.
//
// It leans towards finding something. Kyle's rule (2026-12-01): a song that
// plays with a warning is better than one that does not play at all. So
// nothing here refuses outright except a title with too little in common: a
// different credit, a length well off, a cover, a live take, a karaoke track
// all cost points instead, so the real recording wins whenever it is there and
// the others are what is left when it is not.

// LooseThreshold is the score a loose candidate needs.
const LooseThreshold = 0.65

// looseMinDurationSlackMs and looseDurationSlack bound how far apart two
// lengths may be and still be worth asking about: twenty seconds, or 40% of
// the song's length when that is more. A strict match allows five seconds.
const (
	looseMinDurationSlackMs int64 = 20_000
	looseDurationSlack            = 0.40
)

var (
	// What a release adds to a title without changing the song: "Single
	// Version", "Remastered 2011", "Mono", "From the film ...", "Medley".
	releaseNotesBracket = regexp.MustCompile(`(?i)[\(\[]\s*((\d{4}\s*)?(digital(ly)?\s*)?re-?master(ed)?(\s*(in\s*)?\d{4})?(\s*version)?|(single|album|original|lp|45)\s*(version|mix|edit)|mono(\s*version)?|stereo(\s*version)?|from\s[^\)\]]*|medley|bonus\s*track)\s*[\)\]]`)
	releaseNotesSuffix  = regexp.MustCompile(`(?i)\s*[-–—]\s*((\d{4}\s*)?(digital(ly)?\s*)?re-?master(ed)?(\s*(in\s*)?\d{4})?(\s*version)?|(single|album|original|lp|45)\s*(version|mix|edit)|mono(\s*version)?|stereo(\s*version)?|from\s.*|medley|bonus\s*track)\s*$`)

	// What makes a different recording of the same song: a hit carrying one of
	// these, for a song that does not, is somebody else's take on it.
	otherRecording = regexp.MustCompile(`(?i)\b(tribute|in\s+the\s+style\s+of|originally\s+(performed|by)|made\s+(popular|famous)\s+by|as\s+made\s+famous|cover(ed)?\s+(by|version)|piano\s+version|sing[\s-]?along|remix|live|sped\s+up|slowed|nightcore|acoustic|demo)\b`)
	// And these are not the song at all to somebody listening for it: nobody
	// is singing. The last thing to play.
	noVocals = regexp.MustCompile(`(?i)\b(karaoke|instrumental|backing\s+track|lullaby|8[\s-]?bit|music\s+box)\b`)
)

// accentFold maps the accented Latin letters titles are most often spelled
// with or without - "¿Dónde Está Santa Claus?" and "Donde Esta Santa Claus" -
// to their plain letters.
var accentFold = strings.NewReplacer(
	"á", "a", "à", "a", "â", "a", "ä", "a", "ã", "a", "å", "a",
	"é", "e", "è", "e", "ê", "e", "ë", "e",
	"í", "i", "ì", "i", "î", "i", "ï", "i",
	"ó", "o", "ò", "o", "ô", "o", "ö", "o", "õ", "o", "ø", "o",
	"ú", "u", "ù", "u", "û", "u", "ü", "u",
	"ñ", "n", "ç", "c", "ý", "y", "ÿ", "y", "ß", "ss",
)

// CoreTitle is a title reduced to the song: release notes and the strict
// normaliser's noise gone, accents folded.
func CoreTitle(raw string) string {
	s := releaseNotesBracket.ReplaceAllString(raw, " ")
	s = releaseNotesSuffix.ReplaceAllString(s, " ")
	return collapse(accentFold.Replace(NormalizeTitle(s)))
}

// recordingPenalty is what a hit's kind of recording costs it, for a song that
// is not that kind itself: nothing for the song, a quarter for somebody else's
// take on it, four tenths for one nobody sings on.
func recordingPenalty(want, hit Candidate) float64 {
	hitText := hit.Title + " " + strings.Join(hit.Artists, " ")
	switch {
	case noVocals.MatchString(hitText) && !noVocals.MatchString(want.Title):
		return 0.6
	case otherRecording.MatchString(hitText) && !otherRecording.MatchString(want.Title):
		return 0.75
	}
	return 1
}

// LooseScore is how alike two songs are to a listener, in [0,1]. Only a title
// with too little in common scores 0; everything else costs points.
func LooseScore(want, hit Candidate) float64 {
	title := looseTitle(CoreTitle(want.Title), CoreTitle(hit.Title))
	if title < 0.5 {
		return 0
	}

	// Nobody in common is most likely a cover - or a platform crediting the
	// artist under a channel's name. It scores nothing, and the title and the
	// length have to carry it.
	artist := 0.5
	wantWords, hitWords := artistWords(want.Artists), artistWords(hit.Artists)
	// A fan upload names the artist in its title - "Don Janse & his 60 Voice
	// Children's Chorus - Up On the House Top" - and the channel is whoever
	// uploaded it. The artist's words in the title are as good as a credit.
	for word := range tokens(collapse(accentFold.Replace(strings.ToLower(hit.Title)))) {
		if wantWords[word] {
			if hitWords == nil {
				hitWords = map[string]bool{}
			}
			hitWords[word] = true
		}
	}
	if len(wantWords) > 0 && len(hitWords) > 0 {
		artist = containment(wantWords, hitWords)
	}

	// A length well off scores nothing; one more than twice the slack away -
	// an hour-long loop, a whole narrated story - costs a little more.
	duration := 0.5
	penalty := 0.0
	if want.DurationMs > 0 && hit.DurationMs > 0 {
		slack := int64(float64(want.DurationMs) * looseDurationSlack)
		if slack < looseMinDurationSlackMs {
			slack = looseMinDurationSlackMs
		}
		diff := absDiff(want.DurationMs, hit.DurationMs)
		switch {
		case diff <= slack:
			duration = 1 - float64(diff)/float64(slack)
		case diff <= 2*slack:
			duration = 0
		default:
			duration = 0
			penalty = 0.1
		}
	}
	score := (0.5*title + 0.3*artist + 0.2*duration - penalty) * recordingPenalty(want, hit)
	if score < 0 {
		return 0
	}
	return score
}

// looseTitle compares a wanted core title with a found one by their words.
// When one holds most of the other's words - the whole Nutcracker reference
// worded another way, or the first song of a medley - it counts nearly as
// much as the same title. That is generous on purpose: a medley matched to
// its first song plays with a warning, which beats not playing.
//
// "and" is not a word here: "&" is punctuation to the normaliser, so "Rock &
// Roll" and "Rock and Roll" would otherwise differ by it.
func looseTitle(want, found string) float64 {
	switch {
	case want == "" || found == "":
		return 0
	case want == found:
		return 1
	}
	tw, tf := tokens(want), tokens(found)
	delete(tw, "and")
	delete(tf, "and")
	if len(tw) == 0 || len(tf) == 0 {
		return 0
	}
	score := jaccard(tw, tf)
	if min(len(tw), len(tf)) >= 2 {
		if inside := 0.9 * containment(tw, tf); inside > score {
			score = inside
		}
	}
	return score
}

// numbersBonus settles which of several candidates is the right one by the
// numbers in their titles: an opus, a catalogue number, a movement, a part, a
// volume - "Op. 71, No. 14c" against "No. 14b", "Part 2" against "Part 1". It
// moves only the choice between candidates that already passed, never whether
// one passes: a title without numbers, or a platform that leaves them out, is
// matched exactly as before.
func numbersBonus(want, found string) float64 {
	wantNumbers, foundNumbers := numberWords(want), numberWords(found)
	if len(wantNumbers) == 0 || len(foundNumbers) == 0 {
		return 0
	}
	// Measured against the song's own numbers: each one the candidate gets
	// wrong weighs more than one it gets right, because a title worded almost
	// the same with one number different - "No. 14b" for "No. 14c" - is the
	// near miss this is for.
	in := 0
	for number := range wantNumbers {
		if foundNumbers[number] {
			in++
		}
	}
	agree := float64(in) / float64(len(wantNumbers))
	return 0.06*agree - 0.25*(1-agree)
}

// numberWords is every word of a core title that carries a digit: "71", "14c",
// "1007", "2".
func numberWords(title string) map[string]bool {
	out := map[string]bool{}
	for word := range tokens(title) {
		if strings.IndexFunc(word, func(r rune) bool { return r >= '0' && r <= '9' }) >= 0 {
			out[word] = true
		}
	}
	return out
}

// releaseFree is a title with its release notes taken off but otherwise as it
// was written - capitals, "&" and all - for asking a platform with.
func releaseFree(raw string) string {
	s := releaseNotesBracket.ReplaceAllString(raw, " ")
	s = releaseNotesSuffix.ReplaceAllString(s, " ")
	return strings.Join(strings.Fields(s), " ")
}

// swapAnd writes "&" as "and" and "and" as "&": platforms spell a title or a
// duo one way or the other, and their search does not always know they are
// the same.
func swapAnd(s string) string {
	switch {
	case strings.Contains(s, " & "):
		return strings.ReplaceAll(s, " & ", " and ")
	case strings.Contains(strings.ToLower(s), " and "):
		out := strings.ReplaceAll(s, " and ", " & ")
		return strings.ReplaceAll(out, " And ", " & ")
	}
	return ""
}

// maxLooseQueries bounds how many more ways a stubborn song is asked for.
const maxLooseQueries = 5

// looseQueries is every other way to ask a platform for a song nothing has
// found yet, best first: the title without its release notes and the first
// credit; the same with the name a platform was learned to credit that artist
// under; "&" and "and" swapped in the title or the credit; the first song of a
// medley or the movement's own name of a classical reference; and the title
// alone. Each is asked only while the ones before it found nothing.
func looseQueries(rawTitle string, artists []string, learned []string) []string {
	title := releaseFree(rawTitle)
	if title == "" {
		return nil
	}
	first := ""
	if len(artists) > 0 {
		first = strings.TrimSpace(artists[0])
	}
	var out []string
	seen := map[string]bool{}
	add := func(parts ...string) {
		query := strings.TrimSpace(strings.Join(strings.Fields(strings.Join(parts, " ")), " "))
		key := strings.ToLower(query)
		if query == "" || seen[key] || len(out) >= maxLooseQueries {
			return
		}
		seen[key] = true
		out = append(out, query)
	}
	add(title, first)
	for _, alias := range learned {
		add(title, alias)
	}
	if swapped := swapAnd(title); swapped != "" {
		add(swapped, first)
	}
	if swapped := swapAnd(first); swapped != "" {
		add(title, swapped)
	}
	if before, _, ok := strings.Cut(title, " / "); ok && len(strings.Fields(before)) >= 2 {
		add(before, first)
	}
	if i := strings.LastIndex(title, ":"); i >= 0 {
		if movement := strings.TrimSpace(title[i+1:]); len(strings.Fields(movement)) >= 2 {
			add(movement, first)
		}
	}
	add(title)
	return out
}

// containment is how much of the smaller set the larger one holds.
func containment(a, b map[string]bool) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	small, large := a, b
	if len(small) > len(large) {
		small, large = large, small
	}
	in := 0
	for word := range small {
		if large[word] {
			in++
		}
	}
	return float64(in) / float64(len(small))
}

// bestLooseHit picks the hit most like want by the loose score. The provider's
// own order settles near-ties, as it does for the strict score.
func bestLooseHit(want Candidate, hits []hitFrom) (*hitFrom, float64) {
	var (
		best      *hitFrom
		bestScore float64
		bestRank  float64
	)
	for i := range hits {
		hit := &hits[i]
		score := LooseScore(want, Candidate{
			Title:      hit.track.Title,
			Artists:    hit.track.Artists,
			DurationMs: hit.track.DurationMs,
		})
		if score < LooseThreshold {
			continue
		}
		ranked := score + rankBonus(hit.rank) - 1.6*videoPenalty(hit.track) +
			numbersBonus(CoreTitle(want.Title), CoreTitle(hit.track.Title))
		if best == nil || ranked > bestRank {
			best, bestScore, bestRank = hit, score, ranked
		}
	}
	return best, bestScore
}

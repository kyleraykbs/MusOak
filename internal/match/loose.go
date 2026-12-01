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
// with a warning and asks whether it is right. What it will never do is take a
// cover, a karaoke track, a live take or a remix for a song that is none of
// those, or a five-minute narrated version for a three-minute song.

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

	// What makes a different recording of the same song. A hit carrying one
	// of these is only a candidate for a song that carries it too.
	otherRecording = regexp.MustCompile(`(?i)\b(karaoke|tribute|in\s+the\s+style\s+of|originally\s+(performed|by)|made\s+(popular|famous)\s+by|as\s+made\s+famous|cover(ed)?\s+(by|version)|instrumental|backing\s+track|lullaby|8[\s-]?bit|piano\s+version|sing[\s-]?along|remix|live|sped\s+up|slowed|nightcore|acoustic|demo)\b`)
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

// otherRecordingOf reports whether a title or its credits name a kind of
// recording the wanted song does not.
func otherRecordingOf(want, hit Candidate) bool {
	hitText := hit.Title + " " + strings.Join(hit.Artists, " ")
	if !otherRecording.MatchString(hitText) {
		return false
	}
	return !otherRecording.MatchString(want.Title)
}

// LooseScore is how alike two songs are to a listener, in [0,1], or 0 when
// they cannot be the same song at all.
func LooseScore(want, hit Candidate) float64 {
	if otherRecordingOf(want, hit) {
		return 0
	}
	title := looseTitle(CoreTitle(want.Title), CoreTitle(hit.Title))
	if title < 0.5 {
		return 0
	}

	artist := 0.5
	wantWords, hitWords := artistWords(want.Artists), artistWords(hit.Artists)
	if len(wantWords) > 0 && len(hitWords) > 0 {
		artist = containment(wantWords, hitWords)
		if artist == 0 {
			// Nobody in common: the same title by somebody else is a cover.
			return 0
		}
	}

	duration := 0.5
	if want.DurationMs > 0 && hit.DurationMs > 0 {
		slack := int64(float64(want.DurationMs) * looseDurationSlack)
		if slack < looseMinDurationSlackMs {
			slack = looseMinDurationSlackMs
		}
		diff := absDiff(want.DurationMs, hit.DurationMs)
		if diff > slack {
			return 0
		}
		duration = 1 - float64(diff)/float64(slack)
	}
	return 0.5*title + 0.3*artist + 0.2*duration
}

// looseTitle compares two core titles by their words. A title that holds every
// word of a shorter one of two or more words - "Dance of the Sugar Plum Fairy"
// inside the whole Nutcracker reference - counts nearly as much as the same
// title.
func looseTitle(a, b string) float64 {
	switch {
	case a == "" || b == "":
		return 0
	case a == b:
		return 1
	}
	ta, tb := tokens(a), tokens(b)
	score := jaccard(ta, tb)
	if smaller := min(len(ta), len(tb)); smaller >= 2 {
		if inside := 0.9 * containment(ta, tb); inside > score {
			score = inside
		}
	}
	return score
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
		if ranked := score + rankBonus(hit.rank) - 1.6*videoPenalty(hit.track); best == nil || ranked > bestRank {
			best, bestScore, bestRank = hit, score, ranked
		}
	}
	return best, bestScore
}

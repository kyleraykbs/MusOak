package listenbrainz

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/kyleraykbs/MusOak/internal/provider"
)

// Candidates are scored by how alike their tags are to the seed's; one that
// cannot be found scores -1.
func TestTheRankerScoresByTags(t *testing.T) {
	labs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/acr-lookup/json":
			var asked []map[string]string
			_ = json.NewDecoder(r.Body).Decode(&asked)
			var out []map[string]any
			for i, q := range asked {
				if mbid := map[string]string{"Seed": "r-seed", "Alike": "r-alike", "Unlike": "r-unlike"}[q["recording_name"]]; mbid != "" {
					out = append(out, map[string]any{"index": i, "recording_mbid": mbid})
				}
			}
			_ = json.NewEncoder(w).Encode(out)
		case "/bulk-tag-lookup/json":
			_, _ = w.Write([]byte(`[
				{"recording_mbid": "r-seed", "tag": "indie pop", "tag_count": 5, "source": "recording"},
				{"recording_mbid": "r-seed", "tag": "dream pop", "tag_count": 2, "source": "release-group"},
				{"recording_mbid": "r-alike", "tag": "indie pop", "tag_count": 3, "source": "recording"},
				{"recording_mbid": "r-unlike", "tag": "death metal", "tag_count": 9, "source": "artist"}
			]`))
		default:
			t.Errorf("asked %s", r.URL.Path)
		}
	}))
	defer labs.Close()
	scores, err := NewRankerAt(labs.URL, nil).Rank(context.Background(),
		provider.Track{Title: "Seed (Live)", Artists: []string{"Band"}},
		[]provider.Track{
			{Title: "Unlike", Artists: []string{"Other"}},
			{Title: "Alike", Artists: []string{"Other"}},
			{Title: "Nobody Knows", Artists: []string{"Other"}},
		})
	if err != nil {
		t.Fatal(err)
	}
	if !(scores[1] > 0.5 && scores[0] == 0 && scores[2] == -1) {
		t.Fatalf("scores = %v, want alike high, unlike 0, unknown -1", scores)
	}
}

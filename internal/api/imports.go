package api

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/kyleraykbs/MusOak/internal/library"
	"github.com/kyleraykbs/MusOak/internal/store"
)

// Importing a playlist.
//
// One track is a provider search, which takes longer than an HTTP client will
// wait: the request starts the work and answers with a job id, and the client
// watches the job for how far it has got. That count is the whole story of an
// import, which is why it is worth a job of its own.

const (
	// importTimeout bounds a job so a provider that hangs does not hold one for
	// ever. A hundred tracks is a couple of minutes; this is generous.
	importTimeout = 30 * time.Minute
	// importTTL is how long a finished import is remembered, so a client
	// polling every second still sees how it ended.
	importTTL = 10 * time.Minute
)

// playlistImport is one import while it runs.
type playlistImport struct {
	mu       sync.Mutex
	state    string // running, done, failed
	done     int
	total    int
	playable int
	playlist *store.Playlist
	err      string
	ended    time.Time
	// review is every song the import could not settle, as it finds them.
	review []importReviewResponse
}

// importReviewResponse is one song an import wants somebody to look at.
type importReviewResponse struct {
	TrackID    string   `json:"trackId"`
	Position   int      `json:"position"`
	Title      string   `json:"title"`
	Artists    []string `json:"artists"`
	DurationMs int64    `json:"durationMs"`
	// Problem is "missing" or "unsure".
	Problem    string              `json:"problem"`
	Suggestion *suggestionResponse `json:"suggestion,omitempty"`
}

// suggestionResponse is a rendition offered for a missing song: what to attach
// if somebody says yes, and the variant to play a clip of.
type suggestionResponse struct {
	VariantID       string   `json:"variantId"`
	Provider        string   `json:"provider"`
	ProviderTrackID string   `json:"providerTrackId"`
	Title           string   `json:"title"`
	Artists         []string `json:"artists"`
	Album           string   `json:"album,omitempty"`
	DurationMs      int64    `json:"durationMs"`
}

func importReviewFrom(note library.ImportReview) importReviewResponse {
	out := importReviewResponse{
		TrackID: note.TrackID.String(), Position: note.Position, Title: note.Title,
		Artists: note.Artists, DurationMs: note.DurationMs, Problem: note.Problem,
	}
	if out.Artists == nil {
		out.Artists = []string{}
	}
	if suggestion := note.Suggestion; suggestion != nil {
		out.Suggestion = &suggestionResponse{
			VariantID: suggestion.VariantID.String(), Provider: suggestion.Provider,
			ProviderTrackID: suggestion.Track.ProviderTrackID, Title: suggestion.Track.Title,
			Artists: suggestion.Track.Artists, Album: suggestion.Track.Album,
			DurationMs: suggestion.Track.DurationMs,
		}
	}
	return out
}

type playlistImportStatus struct {
	JobID    string            `json:"jobId"`
	State    string            `json:"state"`
	Done     int               `json:"done"`
	Total    int               `json:"total"`
	Playable int               `json:"playable"`
	Playlist *playlistResponse `json:"playlist,omitempty"`
	Error    string            `json:"error,omitempty"`
	// Review is every song the import could not settle so far: nothing found,
	// or found only loosely. A client asks somebody to go through them once
	// the import is done.
	Review []importReviewResponse `json:"review"`
}

// handlePlaylistImportStart starts an import and answers with its id.
func (s *Server) handlePlaylistImportStart(w http.ResponseWriter, r *http.Request) {
	user, ok := s.requireUser(w, r)
	if !ok {
		return
	}
	var req playlistImportRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	providerName := strings.TrimSpace(req.Provider)
	if providerName == "" {
		writeError(w, http.StatusBadRequest, "provider is required")
		return
	}
	providerPlaylistID := providerPlaylistIDFrom(providerName, req.ID, req.URL)
	if providerPlaylistID == "" {
		writeError(w, http.StatusBadRequest, "a playlist id or link is required")
		return
	}

	if len(strings.TrimSpace(req.Name)) > maxNameBytes {
		writeError(w, http.StatusBadRequest, "name is too long")
		return
	}

	job := &playlistImport{state: "running"}
	id := s.imports.add(job)
	go s.runPlaylistImport(job, user.ID, providerName, providerPlaylistID, req.Name)
	writeJSON(w, http.StatusAccepted, playlistImportStatus{JobID: id, State: job.state})
}

// runPlaylistImport does the work the request could not wait for, reporting how
// far it has got as it goes.
func (s *Server) runPlaylistImport(job *playlistImport, userID uuid.UUID, providerName, providerPlaylistID, name string) {
	// The server's own lifetime, not the background: an import still running
	// when the server stops would go on searching providers and writing to a
	// store that has been closed under it.
	ctx, cancel := context.WithTimeout(s.ctx, importTimeout)
	defer cancel()

	result, err := s.library.ImportPlaylist(ctx, userID, providerName, providerPlaylistID, name, func(done, total int) {
		job.mu.Lock()
		job.done, job.total = done, total
		job.mu.Unlock()
	}, func(note library.ImportReview) {
		job.mu.Lock()
		job.review = append(job.review, importReviewFrom(note))
		job.mu.Unlock()
	})

	job.mu.Lock()
	defer job.mu.Unlock()
	job.ended = time.Now()
	if err != nil {
		job.state = "failed"
		job.err = err.Error()
		s.logger.Warn("playlist import failed", "provider", providerName, "playlist", providerPlaylistID, "error", err)
		return
	}
	job.state = "done"
	job.playlist = result.Playlist
	job.playable = result.Playable
	job.done, job.total = result.Added, result.Added
	s.logger.Info("playlist imported", "playlist", result.Playlist.ID, "tracks", result.Added,
		"playable", result.Playable, "to_review", len(result.Review))
	// The playlist is new, so its songs are what to fetch next.
	s.nudgePrefetch()
}

// handlePlaylistImportStatus reports how far an import has got.
func (s *Server) handlePlaylistImportStatus(w http.ResponseWriter, r *http.Request) {
	user, ok := s.requireUser(w, r)
	if !ok {
		return
	}
	jobID := r.PathValue("jobId")
	job, ok := s.imports.get(jobID)
	if !ok {
		writeError(w, http.StatusNotFound, "no such import")
		return
	}

	job.mu.Lock()
	defer job.mu.Unlock()
	out := playlistImportStatus{
		JobID:    jobID,
		State:    job.state,
		Done:     job.done,
		Total:    job.total,
		Playable: job.playable,
		Error:    job.err,
		Review:   append([]importReviewResponse{}, job.review...),
	}
	if job.playlist != nil {
		summary := playlistSummary(job.playlist, user.ID)
		summary.TrackCount = job.done
		out.Playlist = &summary
	}
	writeJSON(w, http.StatusOK, out)
}

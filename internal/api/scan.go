package api

import (
	"time"

	"github.com/kyleraykbs/MusOak/internal/provider"
)

// The library sweep: a platform that came after a song - Spotify, the day its
// key went in - has never been asked about it. Each such song is looked for
// on it once, slowly enough not to trouble the platform's limits, and the
// renditions found join the song (a Spotify one brings its ISRC and details;
// one that can play is another way to play it).
const (
	scanStartDelay = time.Minute
	scanEvery      = 6 * time.Hour
	// scanPause is the wait between two songs: a platform's searches are
	// rationed (Spotify's are), and this is work nobody is waiting on.
	scanPause = 5 * time.Second
	scanBatch = 100
)

func (s *Server) startLibraryScan() {
	go func() {
		timer := time.NewTimer(scanStartDelay)
		defer timer.Stop()
		for {
			select {
			case <-s.ctx.Done():
				return
			case <-timer.C:
			}
			s.scanLibrary()
			timer.Reset(scanEvery)
		}
	}()
}

// scanLibrary asks each platform that searches about every song found before
// it was here and not yet asked about.
func (s *Server) scanLibrary() {
	// Background work: a platform that rations requests counts it against
	// the allowance kept for it, and stops it before people's are touched.
	ctx := provider.Background(s.ctx)
	for _, p := range s.providers.All() {
		if !p.Capabilities().Search {
			continue
		}
		name := p.Name()
		since, err := s.store.ProviderFirstSeen(ctx, name)
		if err != nil {
			s.logger.Warn("library scan: when a platform was first here", "provider", name, "error", err)
			continue
		}
		throttled := func() bool {
			limited, ok := p.(provider.Throttled)
			return ok && limited.Throttled(true)
		}
		found, asked := 0, 0
	songs:
		for ctx.Err() == nil {
			ids, err := s.store.TracksToScan(ctx, name, since, scanBatch)
			if err != nil || len(ids) == 0 {
				break
			}
			for _, id := range ids {
				if ctx.Err() != nil {
					return
				}
				// Out of allowance, or told to wait: the rest waits for the
				// next round, and this song is not counted as asked.
				if throttled() {
					break songs
				}
				attached, err := s.matcher.ScanProvider(ctx, id, name)
				if throttled() {
					break songs
				}
				if err != nil {
					s.logger.Debug("library scan: a song", "provider", name, "track", id, "error", err)
				}
				if attached {
					found++
				}
				asked++
				if err := s.store.MarkScanned(ctx, id, name); err != nil {
					s.logger.Warn("library scan: could not record a song as asked", "error", err)
					return
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(scanPause):
				}
			}
		}
		if asked > 0 || throttled() {
			s.logger.Info("library scan: asked a newer platform about older songs",
				"provider", name, "songs", asked, "found", found, "paused_for_its_limits", throttled())
		}
	}
}

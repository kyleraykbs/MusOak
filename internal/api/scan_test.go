package api

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kyleraykbs/MusOak/internal/store"
)

// A platform first seen today has never been asked about the songs found
// before it; it is asked once, and a song asked about is not asked again.
// The platforms there from the start are not new to anybody.
func TestTheSweepAsksANewPlatformAboutOlderSongsOnce(t *testing.T) {
	c := newHTTPTestServer(t, nil)
	ctx := context.Background()
	db := c.Server.store
	old := &store.Track{ID: uuid.New(), Title: "Older", CreatedAt: time.Now().Add(-48 * time.Hour)}
	if err := db.CreateTrack(ctx, old); err != nil {
		t.Fatal(err)
	}
	since, err := db.ProviderFirstSeen(ctx, "spotify")
	if err != nil {
		t.Fatal(err)
	}
	if time.Since(since) > time.Minute {
		t.Fatalf("a platform new here was first seen %v", since)
	}
	ids, err := db.TracksToScan(ctx, "spotify", since, 10)
	if err != nil || len(ids) != 1 || ids[0] != old.ID {
		t.Fatalf("to scan = %v %v, want the older song", ids, err)
	}
	if err := db.MarkScanned(ctx, old.ID, "spotify"); err != nil {
		t.Fatal(err)
	}
	if ids, _ := db.TracksToScan(ctx, "spotify", since, 10); len(ids) != 0 {
		t.Fatalf("a song already asked about is asked again: %v", ids)
	}
	from, _ := db.ProviderFirstSeen(ctx, "ytmusic")
	if !from.Equal(time.UnixMilli(0)) {
		t.Fatalf("ytmusic was first seen %v, want from the start", from)
	}
}

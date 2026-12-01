package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/kyleraykbs/MusOak/internal/config"
	"github.com/kyleraykbs/MusOak/internal/store"
)

type testClient struct {
	*Server
	t *testing.T
}

// newHTTPTestServer builds a server whose providers are all disabled: tests
// never touch the network.
func newHTTPTestServer(t *testing.T, mutate func(*config.Config)) *testClient {
	t.Helper()
	cfg := config.Default()
	cfg.StorageDir = t.TempDir()
	cfg.Providers.YTMusic.Enabled = false
	cfg.Providers.Spotify.Enabled = false
	// The plain YouTube provider would reach the network; a test wants none of it.
	cfg.Providers.YouTube.Enabled = false
	if mutate != nil {
		mutate(cfg)
	}
	s, err := New(cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	// Test covers are served from httptest servers on 127.0.0.1.
	s.artwork.AllowPrivateHosts()
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	return &testClient{Server: s, t: t}
}

func (c *testClient) do(method, path, token string, body any) *httptest.ResponseRecorder {
	c.t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			c.t.Fatal(err)
		}
		reader = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, reader)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	c.Server.Handler().ServeHTTP(rec, req)
	return rec
}

// doRaw sends a body exactly as given, for requests that must not be marshalled
// first — a body that is not JSON on purpose, for instance.
func (c *testClient) doRaw(method, path, token, body string) *httptest.ResponseRecorder {
	c.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	c.Server.Handler().ServeHTTP(rec, req)
	return rec
}

func (c *testClient) decode(rec *httptest.ResponseRecorder, v any) {
	c.t.Helper()
	if err := json.Unmarshal(rec.Body.Bytes(), v); err != nil {
		c.t.Fatalf("decode %T: %v (body %s)", v, err, rec.Body.String())
	}
}

func (c *testClient) register(username, password string) string {
	c.t.Helper()
	rec := c.do(http.MethodPost, "/api/v1/auth/register", "", map[string]string{
		"username": username, "password": password,
	})
	if rec.Code != http.StatusCreated {
		c.t.Fatalf("register: %d %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Token string `json:"token"`
	}
	c.decode(rec, &out)
	if out.Token == "" {
		c.t.Fatal("register returned no token")
	}
	return out.Token
}

func TestRequireLoginAllowsAnonymousDiscovery(t *testing.T) {
	c := newHTTPTestServer(t, func(cfg *config.Config) { cfg.RequireLogin = true })

	for _, path := range []string{
		"/api/v1/providers",
		"/api/v1/search?q=x",
		"/api/v1/albums/search?q=x",
		"/api/v1/artists/search?q=x",
		"/api/v1/playlists/search?q=x",
	} {
		if rec := c.do(http.MethodGet, path, "", nil); rec.Code != http.StatusOK {
			t.Fatalf("anonymous %s = %d, want 200 (%s)", path, rec.Code, rec.Body.String())
		}
	}

	token := c.register("kyle", "hunter2hunter2")
	if rec := c.do(http.MethodGet, "/api/v1/search?q=x", token, nil); rec.Code != http.StatusOK {
		t.Fatalf("authenticated search = %d, want 200 (%s)", rec.Code, rec.Body.String())
	}
}

// doAs sends a request as a guest: no token, just the member id their browser
// made, which is how a guest is somebody in a room.
func (c *testClient) doAs(method, path, memberID string, body any) *httptest.ResponseRecorder {
	c.t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			c.t.Fatal(err)
		}
		reader = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, reader)
	req.Header.Set(memberHeader, memberID)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	c.Server.Handler().ServeHTTP(rec, req)
	return rec
}

// A room is joined by anybody who has the link, so requireLogin - which is
// about personal library data - does not stand in front of rooms or discovery.
// A guest may search to decide whether signing in is worth doing, then join a
// room and hear what it is playing.
func TestRequireLoginLeavesRoomsAndSearchOpenToGuests(t *testing.T) {
	c := newHTTPTestServer(t, func(cfg *config.Config) { cfg.RequireLogin = true })
	host := c.register("kyle", "hunter2hunter2")

	rec := c.do(http.MethodPost, "/api/v1/rooms", host, map[string]string{"name": "party"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d: %s", rec.Code, rec.Body.String())
	}
	var created roomResponse
	c.decode(rec, &created)
	roomID := created.Room.ID

	rec = c.doAs(http.MethodPost, "/api/v1/rooms/"+roomID+"/join", "guest-1", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("guest join = %d: %s", rec.Code, rec.Body.String())
	}
	var joined roomResponse
	c.decode(rec, &joined)
	if joined.MemberID != "guest-1" {
		t.Errorf("member = %q, want the guest's own id", joined.MemberID)
	}
	found := false
	for _, member := range joined.Room.Members {
		if member.ID == "guest-1" {
			found = true
			if member.UserID != nil {
				t.Error("a guest member is carrying an account")
			}
		}
	}
	if !found {
		t.Errorf("members = %+v, want the guest among them", joined.Room.Members)
	}

	// Following the room, hearing it, and searching for a track are public reads.
	for _, path := range []string{"/api/v1/rooms/" + roomID, "/api/v1/ws"} {
		if rec := c.doAs(http.MethodGet, path, "guest-1", nil); rec.Code == http.StatusUnauthorized {
			t.Errorf("%s = 401 for a guest, want it reachable", path)
		}
	}
	if rec := c.doAs(http.MethodGet, "/api/v1/media/00000000-0000-0000-0000-000000000000", "guest-1", nil); rec.Code == http.StatusUnauthorized {
		t.Error("media = 401 for a guest, want it reachable")
	}
	if rec := c.do(http.MethodGet, "/api/v1/search?q=x", "", nil); rec.Code != http.StatusOK {
		t.Errorf("guest search = %d, want 200", rec.Code)
	}
}

func TestGuestReadsButHasNoPersonalData(t *testing.T) {
	c := newHTTPTestServer(t, nil)

	if rec := c.do(http.MethodGet, "/api/v1/providers", "", nil); rec.Code != http.StatusOK {
		t.Errorf("providers = %d, want 200", rec.Code)
	}
	rec := c.do(http.MethodGet, "/api/v1/search?q=anything", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("search = %d, want 200", rec.Code)
	}
	var search struct {
		Groups []struct{} `json:"groups"`
		Errors []struct {
			Provider string `json:"provider"`
		} `json:"providerErrors"`
	}
	c.decode(rec, &search)
	if len(search.Groups) != 0 || len(search.Errors) != 0 {
		t.Errorf("search with no providers = %+v", search)
	}

	rec = c.do(http.MethodGet, "/api/v1/me", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("me = %d, want 200", rec.Code)
	}
	var me struct {
		Authenticated bool `json:"authenticated"`
		Guest         bool `json:"guest"`
	}
	c.decode(rec, &me)
	if me.Authenticated || !me.Guest {
		t.Errorf("me = %+v, want an anonymous guest", me)
	}

	for _, path := range []string{"/api/v1/me/favorites", "/api/v1/me/providers/ranking"} {
		if rec := c.do(http.MethodGet, path, "", nil); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s = %d, want 401 for a guest", path, rec.Code)
		}
	}
}

func TestFavoritesFlow(t *testing.T) {
	c := newHTTPTestServer(t, nil)
	token := c.register("kyle", "hunter2hunter2")

	track := &store.Track{Title: "Song", DurationMs: 180_000}
	if err := c.store.CreateTrack(context.Background(), track); err != nil {
		t.Fatal(err)
	}

	rec := c.do(http.MethodPost, "/api/v1/me/favorites", token, map[string]string{"trackId": track.ID.String()})
	if rec.Code != http.StatusNoContent {
		t.Fatalf("add favorite = %d: %s", rec.Code, rec.Body.String())
	}
	// Idempotent.
	if rec := c.do(http.MethodPost, "/api/v1/me/favorites", token, map[string]string{"trackId": track.ID.String()}); rec.Code != http.StatusNoContent {
		t.Fatalf("second add = %d", rec.Code)
	}

	rec = c.do(http.MethodGet, "/api/v1/me/favorites", token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list = %d", rec.Code)
	}
	var list struct {
		Tracks []struct {
			ID    string `json:"id"`
			Title string `json:"title"`
		} `json:"tracks"`
	}
	c.decode(rec, &list)
	if len(list.Tracks) != 1 || list.Tracks[0].ID != track.ID.String() || list.Tracks[0].Title != "Song" {
		t.Fatalf("favorites = %+v", list)
	}

	if rec := c.do(http.MethodDelete, "/api/v1/me/favorites/"+track.ID.String(), token, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("remove = %d", rec.Code)
	}
	if rec := c.do(http.MethodDelete, "/api/v1/me/favorites/"+track.ID.String(), token, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("second remove = %d, want 404", rec.Code)
	}
	if rec := c.do(http.MethodPost, "/api/v1/me/favorites", token, map[string]string{"trackId": "not-a-uuid"}); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad trackId = %d, want 400", rec.Code)
	}
}

func TestRankingFlow(t *testing.T) {
	c := newHTTPTestServer(t, nil)
	token := c.register("kyle", "hunter2hunter2")

	rec := c.do(http.MethodGet, "/api/v1/me/providers/ranking", token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get ranking = %d", rec.Code)
	}
	var before rankingResponse
	c.decode(rec, &before)
	if len(before.Ranking) != 0 {
		t.Errorf("initial ranking = %v, want empty", before.Ranking)
	}
	if len(before.Effective) == 0 || len(before.Default) == 0 {
		t.Errorf("effective/default missing: %+v", before)
	}

	rec = c.do(http.MethodPut, "/api/v1/me/providers/ranking", token, map[string][]string{
		"ranking": {"ytmusic", "spotify"},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("put ranking = %d: %s", rec.Code, rec.Body.String())
	}
	var after rankingResponse
	c.decode(rec, &after)
	if len(after.Ranking) != 2 || after.Ranking[0] != "ytmusic" {
		t.Fatalf("ranking = %+v", after)
	}
	if len(after.Effective) != 4 || after.Effective[0] != "self" || after.Effective[1] != "uploaded" || after.Effective[2] != "ytmusic" {
		t.Fatalf("effective = %+v", after.Effective)
	}

	rec = c.do(http.MethodPut, "/api/v1/me/providers/ranking", token, map[string][]string{"ranking": {"deezer"}})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown provider = %d, want 400", rec.Code)
	}
}

// The effective order must name every enabled provider, even when the
// configured default order predates one - here ytmusic is enabled on the build
// but the default was written when only spotify was.
func TestRankingEffectiveCoversEnabledProviders(t *testing.T) {
	c := newHTTPTestServer(t, func(cfg *config.Config) {
		cfg.Providers.YTMusic.Enabled = true
		cfg.DefaultProviderOrder = []string{"spotify"}
	})
	token := c.register("kyle", "hunter2hunter2")

	rec := c.do(http.MethodGet, "/api/v1/me/providers/ranking", token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get ranking = %d: %s", rec.Code, rec.Body.String())
	}
	var got rankingResponse
	c.decode(rec, &got)
	if len(got.Effective) != 4 || got.Effective[0] != "self" || got.Effective[1] != "uploaded" ||
		got.Effective[2] != "spotify" || got.Effective[3] != "ytmusic" {
		t.Fatalf("effective = %v, want [self uploaded spotify ytmusic]", got.Effective)
	}
	// The configured default itself keeps its order.
	if len(got.Default) != 1 || got.Default[0] != "spotify" {
		t.Fatalf("default = %v, want [spotify]", got.Default)
	}
}

func TestLibraryImportAndMediaServing(t *testing.T) {
	c := newHTTPTestServer(t, nil)
	source := toneFile(t, t.TempDir(), "My Song.opus")

	c.TrustLocalOwner() // the CLI's own server: its one client may import any file
	rec := c.do(http.MethodPost, "/api/v1/library/import", "", map[string]string{"path": source})
	if rec.Code != http.StatusOK {
		t.Fatalf("import = %d: %s", rec.Code, rec.Body.String())
	}
	var imported struct {
		Imported []struct {
			Track struct {
				ID    string `json:"id"`
				Title string `json:"title"`
			} `json:"track"`
			Variant struct {
				ID       string `json:"id"`
				Provider string `json:"provider"`
				Media    struct {
					State      string `json:"state"`
					Bytes      int64  `json:"bytes"`
					DurationMs int64  `json:"durationMs"`
				} `json:"media"`
			} `json:"variant"`
		} `json:"imported"`
	}
	c.decode(rec, &imported)
	if len(imported.Imported) != 1 {
		t.Fatalf("imported %d entries", len(imported.Imported))
	}
	entry := imported.Imported[0]
	if entry.Track.Title != "My Song" {
		t.Errorf("title = %q", entry.Track.Title)
	}
	if entry.Variant.Provider != "local" || entry.Variant.Media.State != "ready" {
		t.Errorf("variant = %+v", entry.Variant)
	}
	if entry.Variant.Media.DurationMs <= 0 {
		t.Errorf("duration = %d", entry.Variant.Media.DurationMs)
	}

	// The imported file is playable over HTTP, with a sha256 ETag.
	mediaPath := "/api/v1/media/" + entry.Variant.ID
	rec = c.do(http.MethodGet, mediaPath, "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("media = %d", rec.Code)
	}
	// The file was measured as it came in, and says how loud it is.
	if lufs := rec.Header().Get("X-Loudness-LUFS"); lufs == "" {
		t.Error("an imported file was served without its loudness")
	}
	if rec.Header().Get("ETag") == "" {
		t.Error("media response has no ETag")
	}
	if int64(rec.Body.Len()) != entry.Variant.Media.Bytes {
		t.Errorf("body = %d bytes, want %d", rec.Body.Len(), entry.Variant.Media.Bytes)
	}

	req := httptest.NewRequest(http.MethodGet, mediaPath, nil)
	req.Header.Set("Range", "bytes=0-15")
	rangeRec := httptest.NewRecorder()
	c.Server.Handler().ServeHTTP(rangeRec, req)
	if rangeRec.Code != http.StatusPartialContent || rangeRec.Body.Len() != 16 {
		t.Errorf("range request = %d, %d bytes", rangeRec.Code, rangeRec.Body.Len())
	}

	// The track is now browsable through the track endpoints.
	rec = c.do(http.MethodGet, "/api/v1/tracks/"+entry.Track.ID+"/variants", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("variants = %d", rec.Code)
	}
	var variants struct {
		Variants []struct {
			Provider string `json:"provider"`
		} `json:"variants"`
	}
	c.decode(rec, &variants)
	if len(variants.Variants) != 1 || variants.Variants[0].Provider != "local" {
		t.Fatalf("variants = %+v", variants)
	}
}

// An imported file keeps the cover it carries. A browser measured "recorded
// artworkUrl for 0 of 3 imported songs": the import read the tags and dropped
// the picture. It is filed in the artwork cache and recorded on the track, so
// the path an uploaded cover is served from answers for it too.
func TestLibraryImportRecordsEmbeddedCover(t *testing.T) {
	c := newHTTPTestServer(t, nil)
	dir := t.TempDir()
	source, picturePath := mp3WithCoverFile(t, dir)
	picture, err := os.ReadFile(picturePath)
	if err != nil {
		t.Fatalf("read the embedded picture: %v", err)
	}

	c.TrustLocalOwner() // the CLI's own server: its one client may import any file
	rec := c.do(http.MethodPost, "/api/v1/library/import", "", map[string]string{"path": source})
	if rec.Code != http.StatusOK {
		t.Fatalf("import = %d: %s", rec.Code, rec.Body.String())
	}
	var imported struct {
		Imported []struct {
			Track struct {
				ID         string `json:"id"`
				Title      string `json:"title"`
				ArtworkURL string `json:"artworkUrl"`
			} `json:"track"`
		} `json:"imported"`
	}
	c.decode(rec, &imported)
	if len(imported.Imported) != 1 {
		t.Fatalf("imported %d entries", len(imported.Imported))
	}
	track := imported.Imported[0].Track
	if track.Title != "Covered Song" {
		t.Errorf("title = %q, want the tag's", track.Title)
	}
	if track.ArtworkURL != "/api/v1/artwork/track/"+track.ID {
		t.Fatalf("artworkUrl = %q, want this server's own path", track.ArtworkURL)
	}

	// The path serves the picture the tag carried, byte for byte, out of the
	// cache the import filed it in.
	rec = c.do(http.MethodGet, track.ArtworkURL, "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("artwork = %d: %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Type"); got != "image/jpeg" {
		t.Errorf("content type = %q, want image/jpeg", got)
	}
	if !bytes.Equal(rec.Body.Bytes(), picture) {
		t.Errorf("served %d bytes, want the %d the file embedded", rec.Body.Len(), len(picture))
	}
	rec = c.do(http.MethodGet, track.ArtworkURL, "", nil)
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), picture) {
		t.Errorf("second artwork request = %d, %d bytes", rec.Code, rec.Body.Len())
	}
}

// A file with no picture still imports, and records no cover: the picture is a
// bonus, never a condition.
func TestLibraryImportWithoutCoverRecordsNone(t *testing.T) {
	c := newHTTPTestServer(t, nil)
	source := toneFile(t, t.TempDir(), "Bare.opus")

	c.TrustLocalOwner() // the CLI's own server: its one client may import any file
	rec := c.do(http.MethodPost, "/api/v1/library/import", "", map[string]string{"path": source})
	if rec.Code != http.StatusOK {
		t.Fatalf("import = %d: %s", rec.Code, rec.Body.String())
	}
	var imported struct {
		Imported []struct {
			Track struct {
				ID         string `json:"id"`
				ArtworkURL string `json:"artworkUrl"`
			} `json:"track"`
		} `json:"imported"`
	}
	c.decode(rec, &imported)
	if len(imported.Imported) != 1 {
		t.Fatalf("imported %d entries", len(imported.Imported))
	}
	track := imported.Imported[0].Track
	if track.ArtworkURL != "" {
		t.Errorf("artworkUrl = %q, want none", track.ArtworkURL)
	}
	if rec := c.do(http.MethodGet, "/api/v1/artwork/track/"+track.ID, "", nil); rec.Code != http.StatusNotFound {
		t.Errorf("artwork for a track with no cover = %d, want 404", rec.Code)
	}
}

func TestMediaDownloadRejectsUnknownVariant(t *testing.T) {
	c := newHTTPTestServer(t, nil)
	rec := c.do(http.MethodPost, "/api/v1/media/00000000-0000-0000-0000-000000000000/download", "", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("download = %d, want 404", rec.Code)
	}
	if rec := c.do(http.MethodPost, "/api/v1/media/not-a-uuid/download", "", nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad id = %d, want 400", rec.Code)
	}
}

// toneFile renders a short sine wave opus file.
func toneFile(t *testing.T, dir, name string) string {
	t.Helper()
	dst := filepath.Join(dir, name)
	if err := renderFFmpeg(t, "-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=1.0",
		"-c:a", "libopus", "-f", "opus", dst); err != nil {
		t.Skipf("ffmpeg unavailable: %v", err)
	}
	return dst
}

// mp3WithCoverFile renders a one-second mp3 with an embedded JPEG cover, and
// returns the audio beside the picture it embedded so a test can compare what
// the server hands back with what went in. ffmpeg renders the cover first and
// copies it into the tag unchanged, which is the shape a file off somebody's
// disk has.
func mp3WithCoverFile(t *testing.T, dir string) (audio, picture string) {
	t.Helper()
	picture = filepath.Join(dir, "cover.jpg")
	if err := renderFFmpeg(t, "-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "color=c=red:s=64x64:d=1", "-frames:v", "1", picture); err != nil {
		t.Skipf("ffmpeg unavailable: %v", err)
	}
	audio = filepath.Join(dir, "Covered Song.mp3")
	if err := renderFFmpeg(t, "-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=1.0",
		"-i", picture,
		"-map", "0:a", "-map", "1:v",
		"-c:a", "libmp3lame", "-c:v", "copy",
		"-id3v2_version", "3",
		"-metadata", "title=Covered Song",
		"-metadata", "artist=An Artist",
		"-metadata", "album=An Album",
		"-metadata:s:v", "title=Album cover",
		"-metadata:s:v", "comment=Cover (front)",
		audio); err != nil {
		t.Skipf("ffmpeg cannot embed a cover: %v", err)
	}
	return audio, picture
}

// renderFFmpeg runs one ffmpeg fixture render, reporting what it said when it
// fails.
func renderFFmpeg(t *testing.T, args ...string) error {
	t.Helper()
	cmd := exec.Command("ffmpeg", args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%w: %s", err, stderr.String())
	}
	return nil
}

// Over the network an import reads the server's own disk, so it is for an
// account and for the directories the owner named - not for whoever can reach
// the port, and not for any path at all.
func TestLibraryImportIsForAccountsInsideTheImportDirs(t *testing.T) {
	music := t.TempDir()
	elsewhere := t.TempDir()
	c := newHTTPTestServer(t, func(cfg *config.Config) { cfg.Media.ImportDirs = []string{music} })
	inside := toneFile(t, music, "Inside.opus")
	outside := toneFile(t, elsewhere, "Outside.opus")
	token := c.register("kyle", "hunter2hunter2")

	if rec := c.do(http.MethodPost, "/api/v1/library/import", "", map[string]string{"path": inside}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("a guest's import = %d, want 401", rec.Code)
	}
	if rec := c.do(http.MethodPost, "/api/v1/library/import", token, map[string]string{"path": outside}); rec.Code != http.StatusForbidden {
		t.Fatalf("an import from outside the import dirs = %d, want 403: %s", rec.Code, rec.Body.String())
	}
	if rec := c.do(http.MethodPost, "/api/v1/library/import", token, map[string]string{"dir": "/"}); rec.Code != http.StatusForbidden {
		t.Fatalf("an import of the whole disk = %d, want 403", rec.Code)
	}
	// A way out of the directory by name is still outside it.
	escape := filepath.Join(music, "..", filepath.Base(elsewhere), "Outside.opus")
	if rec := c.do(http.MethodPost, "/api/v1/library/import", token, map[string]string{"path": escape}); rec.Code != http.StatusForbidden {
		t.Fatalf("an import through .. = %d, want 403", rec.Code)
	}
	if rec := c.do(http.MethodPost, "/api/v1/library/import", token, map[string]string{"path": inside}); rec.Code != http.StatusOK {
		t.Fatalf("an account's import from an import dir = %d: %s", rec.Code, rec.Body.String())
	}
}

// With no directories named, nothing on the server's disk is importable over
// the API, account or not.
func TestLibraryImportIsOffUntilADirectoryIsNamed(t *testing.T) {
	c := newHTTPTestServer(t, nil)
	source := toneFile(t, t.TempDir(), "Song.opus")
	token := c.register("kyle", "hunter2hunter2")
	if rec := c.do(http.MethodPost, "/api/v1/library/import", token, map[string]string{"path": source}); rec.Code != http.StatusForbidden {
		t.Fatalf("import with no import dirs = %d, want 403", rec.Code)
	}
}

// With requireLogin on, a room guest can still follow and act in a room and
// hear it - its own plays and cancels reach only its own downloads - but not
// make rooms.
func TestRequireLoginLeavesGuestsWhatARoomNeeds(t *testing.T) {
	for _, tc := range []struct {
		method, target string
		public         bool
	}{
		{"GET", "/api/v1/rooms", true},
		{"POST", "/api/v1/rooms", false},
		{"POST", "/api/v1/rooms/r1/join", true},
		{"POST", "/api/v1/rooms/r1/skip", true},
		{"GET", "/api/v1/media/v1", true},
		{"GET", "/api/v1/media/v1/status", true},
		{"POST", "/api/v1/media/v1/download", true},
		{"POST", "/api/v1/media/v1/download?priority=1", true},
		{"DELETE", "/api/v1/media/v1/download", true},
		{"GET", "/api/v1/me/playlists", false},
		{"GET", "/api/v1/search", true},
	} {
		if got := isPublic(httptest.NewRequest(tc.method, tc.target, nil)); got != tc.public {
			t.Errorf("%s %s public = %v, want %v", tc.method, tc.target, got, tc.public)
		}
	}
}

// A download is attributed to who asked: the account, else the guest's member
// id, else the address - so one listener's next song stops only their own last.
func TestRequesterOfNamesWhoAsked(t *testing.T) {
	guest := httptest.NewRequest("POST", "/api/v1/media/x/download", nil)
	guest.Header.Set(memberHeader, "browser-1")
	if got := requesterOf(guest); got != "member:browser-1" {
		t.Errorf("guest = %q", got)
	}
	anonymous := httptest.NewRequest("POST", "/api/v1/media/x/download", nil)
	anonymous.RemoteAddr = "192.0.2.4:5555"
	if got := requesterOf(anonymous); got != "addr:192.0.2.4" {
		t.Errorf("anonymous = %q", got)
	}
	user := &store.User{ID: uuid.New()}
	signedIn := guest.WithContext(context.WithValue(guest.Context(), userKey, user))
	if got := requesterOf(signedIn); got != "user:"+user.ID.String() {
		t.Errorf("signed in = %q, want the account over the member header", got)
	}
}

// A visitor is handed an account without signing up, can use what only
// accounts could, and keeps it all when they sign up from it.
func TestGuestAccountOverHTTP(t *testing.T) {
	// The sign-in budget is not what this is about, and the journey below
	// spends more of it in a millisecond than a person does in a minute.
	c := newHTTPTestServer(t, func(cfg *config.Config) { cfg.RateLimit.LoginPerMinute = 0 })

	var me map[string]any
	c.decode(c.do(http.MethodGet, "/api/v1/me", "", nil), &me)
	if me["guestAccounts"] != true {
		t.Fatalf("the server does not say it gives guest accounts: %v", me)
	}

	rec := c.do(http.MethodPost, "/api/v1/auth/guest", "", map[string]string{"name": "Sofa"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("guest = %d %s", rec.Code, rec.Body.String())
	}
	var guest authResponse
	c.decode(rec, &guest)
	if guest.Token == "" || !guest.User.Guest {
		t.Fatalf("guest answer = %+v", guest)
	}
	// Asking again as that guest is the same account, not another one.
	var again authResponse
	c.decode(c.do(http.MethodPost, "/api/v1/auth/guest", guest.Token, nil), &again)
	if again.User.ID != guest.User.ID {
		t.Fatalf("a second ask made a second guest: %s then %s", guest.User.ID, again.User.ID)
	}

	c.decode(c.do(http.MethodGet, "/api/v1/me", guest.Token, nil), &me)
	if me["authenticated"] != true || me["guest"] != true || me["displayName"] != "Sofa" {
		t.Fatalf("me as a guest = %v", me)
	}
	// What only an account could do: a playlist of their own.
	rec = c.do(http.MethodPost, "/api/v1/me/playlists", guest.Token, map[string]string{"name": "made as a guest"})
	if rec.Code != http.StatusCreated && rec.Code != http.StatusOK {
		t.Fatalf("a guest could not make a playlist: %d %s", rec.Code, rec.Body.String())
	}
	// A guest has no password to change.
	rec = c.do(http.MethodPost, "/api/v1/me/password", guest.Token, map[string]string{"currentPassword": "", "newPassword": "x"})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("a guest changing a password = %d %s", rec.Code, rec.Body.String())
	}

	// Signing up from the guest account keeps its id and what is on it.
	rec = c.do(http.MethodPost, "/api/v1/auth/register", guest.Token, map[string]string{"username": "sofa", "password": "hunter2"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("register as a guest = %d %s", rec.Code, rec.Body.String())
	}
	var account authResponse
	c.decode(rec, &account)
	if account.User.ID != guest.User.ID || account.User.Guest {
		t.Fatalf("the account = %+v, want the guest's own id and no longer a guest", account.User)
	}
	rec = c.do(http.MethodGet, "/api/v1/me/playlists", account.Token, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "made as a guest") {
		t.Fatalf("the playlist made as a guest is not on the account: %d %s", rec.Code, rec.Body.String())
	}

	// A login-only server hands none out, and says so.
	closed := newHTTPTestServer(t, func(cfg *config.Config) { cfg.RequireLogin = true })
	if rec := closed.do(http.MethodPost, "/api/v1/auth/guest", "", nil); rec.Code != http.StatusUnauthorized && rec.Code != http.StatusForbidden {
		t.Fatalf("a login-only server gave a guest account: %d", rec.Code)
	}
}

// A rating and being a favourite are two things: the choice is kept beside the
// rating, sent alone it leaves the rating, and the list says it.
func TestAFavouriteChoiceIsKeptBesideTheRating(t *testing.T) {
	c := newHTTPTestServer(t, nil)
	token := c.register("kyle", "hunter2hunter2")
	track := seedTracks(t, c, "Holly Jolly")[0]
	if rec := c.do(http.MethodPost, "/api/v1/me/favorites", token, map[string]any{"trackId": track.ID.String(), "rating": 2.5}); rec.Code != http.StatusNoContent {
		t.Fatalf("rate = %d: %s", rec.Code, rec.Body.String())
	}
	list := func() trackResponse {
		t.Helper()
		var out struct {
			Tracks []trackResponse `json:"tracks"`
		}
		c.decode(c.do(http.MethodGet, "/api/v1/me/favorites", token, nil), &out)
		if len(out.Tracks) != 1 {
			t.Fatalf("favourites = %+v", out.Tracks)
		}
		return out.Tracks[0]
	}
	if got := list(); got.Favourite != "auto" || got.Rating != 2.5 {
		t.Fatalf("after rating = %+v, want auto at 2.5", got)
	}
	if rec := c.do(http.MethodPost, "/api/v1/me/favorites", token, map[string]any{"trackId": track.ID.String(), "favourite": "yes"}); rec.Code != http.StatusNoContent {
		t.Fatalf("choose = %d: %s", rec.Code, rec.Body.String())
	}
	if got := list(); got.Favourite != "yes" || got.Rating != 2.5 {
		t.Fatalf("after choosing = %+v, want yes with the rating kept", got)
	}
	if rec := c.do(http.MethodPost, "/api/v1/me/favorites", token, map[string]any{"trackId": track.ID.String(), "favourite": "maybe"}); rec.Code != http.StatusBadRequest {
		t.Fatalf("a bad choice = %d, want 400", rec.Code)
	}
}

// Package store is the SQLite persistence layer.
//
// Everything relational lives here: the canonical track graph (tracks,
// artists, albums), the per-provider variants, the media files on disk,
// accounts, favorites and provider rankings. Repositories are exposed as
// narrow interfaces so consumers depend on one aggregate at a time and tests
// can run against an in-memory database.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	_ "modernc.org/sqlite" // pure-Go SQLite driver
)

// Sentinel errors returned by every repository.
var (
	// ErrNotFound means the row does not exist.
	ErrNotFound = errors.New("not found")
	// ErrConflict means a uniqueness or foreign-key constraint was violated.
	ErrConflict = errors.New("conflict")
)

// Track is the canonical song. Provider renditions hang off it as Variants.
type Track struct {
	ID         uuid.UUID
	Title      string
	DurationMs int64
	CreatedAt  time.Time
	// ArtworkURL is where the track's image came from; the API turns it into a
	// path on this server.
	ArtworkURL string
	// UnverifiedVariant is the rendition attached to this track by a loose
	// match - the title, credits or length did not agree closely enough to be
	// sure - until somebody has said whether it is the right song. uuid.Nil
	// when the track's sources were matched strictly or confirmed.
	UnverifiedVariant uuid.UUID
}

// Unverified reports whether the track's source is a loose match nobody has
// confirmed yet.
func (t Track) Unverified() bool { return t.UnverifiedVariant != uuid.Nil }

// Artist is a canonical artist identity.
type Artist struct {
	ID   uuid.UUID
	Name string
	// ArtworkURL is where the artist's portrait came from.
	ArtworkURL string
}

// Album is a canonical album. Its identity is the title plus its primary
// artist, so two artists may each have a "Greatest Hits".
type Album struct {
	ID    uuid.UUID
	Title string
	// Kind is what the album is to a listener. "album" is a record; "singles"
	// is the container an artist's single releases are collected into, which is
	// not a release of anybody's and carries no provider variant. What a
	// *release* is - album, single or EP - lives on its AlbumVariant.Kind.
	Kind      string
	CreatedAt time.Time
	// ArtworkURL is where the cover came from.
	ArtworkURL string
}

// Variant is one provider's (or the local library's) rendition of a track.
type Variant struct {
	ID              uuid.UUID
	TrackID         uuid.UUID
	Provider        string
	ProviderTrackID string
	Title           string
	Artists         []string
	Album           string
	DurationMs      int64
	Downloadable    bool
	ISRC            string
	CreatedAt       time.Time
}

// MediaFile is a finished .opus file on disk for a variant.
type MediaFile struct {
	VariantID    uuid.UUID
	Path         string
	SHA256       string
	DurationMs   int64
	Bytes        int64
	DownloadedAt time.Time
	// AccessedAt is when the file was last served; eviction uses it as the
	// least-recently-used key.
	AccessedAt time.Time
	// LoudnessLUFS is the file's integrated loudness (EBU R128), measured once;
	// it is meaningful only when LoudnessKnown. A player levels songs from
	// different providers with it, which otherwise jump in volume.
	LoudnessLUFS  float64
	LoudnessKnown bool
}

// User is a local account.
type User struct {
	ID           uuid.UUID
	Username     string
	PasswordHash string
	// DisplayName and IconURL are what other people see; Username is how you
	// sign in. LastPlayedAt is what "online" is derived from.
	DisplayName string
	IconURL     string
	// IconVersion changes whenever the icon does. It is what makes a new
	// picture a new URL for everybody, rather than the same one a browser will
	// happily keep for a week.
	IconVersion  int
	LastPlayedAt time.Time
	CreatedAt    time.Time
	// Guest marks an account nobody has put a username and password on yet:
	// made for a visitor so that they have somewhere to keep playlists,
	// favourites and history, and either claimed (it becomes an ordinary
	// account) or folded into the account they sign in to.
	Guest bool
	// SearchPlatforms is the platforms this account wants a search to ask by
	// default. It is empty when the account never chose, in which case the
	// client's own default applies.
	SearchPlatforms []string
}

// Session is a bearer token. Only the hash of the token is stored.
type Session struct {
	TokenHash string
	UserID    uuid.UUID
	CreatedAt time.Time
	ExpiresAt time.Time
}

// TrackRepo is the canonical-track side of the library.
type TrackRepo interface {
	CreateTrack(ctx context.Context, t *Track) error
	Track(ctx context.Context, id uuid.UUID) (*Track, error)
	// TrackByISRC finds the canonical track that already has a variant with
	// this ISRC (the strongest match signal).
	TrackByISRC(ctx context.Context, isrc string) (*Track, error)
	// CandidateTracks lists tracks whose duration is close enough to be the
	// same recording, or that have no known duration. A non-positive
	// durationMs means "no duration filter".
	CandidateTracks(ctx context.Context, durationMs, toleranceMs int64, limit int) ([]Track, error)
	// DeleteTrack removes a canonical track nothing points at any more.
	DeleteTrack(ctx context.Context, id uuid.UUID) error
	// SetIcon records a new picture for an account and counts the change, which
	// is what tells every client to fetch it again.
	SetIcon(ctx context.Context, id uuid.UUID, iconURL string) error
	// MergeTracks joins two canonical rows for the same recording: everything
	// pointing at drop moves to keep, and drop goes away. It is what makes a
	// library that matched one song twice playable again.
	MergeTracks(ctx context.Context, keep, drop uuid.UUID) error
	// AlbumCandidates and ArtistCandidates are the prefilter for collection
	// matching; see AlbumRepo and ArtistRepo for the rest.
	AlbumCandidates(ctx context.Context, titleKey, artistKey string, limit int) ([]Album, error)
	ArtistCandidates(ctx context.Context, normalized string, limit int) ([]Artist, error)
	SetTrackDuration(ctx context.Context, id uuid.UUID, durationMs int64) error
	TrackArtists(ctx context.Context, id uuid.UUID) ([]Artist, error)
	// TrackArtistsFor and TrackAlbumsFor are the batch reads matching uses:
	// one query for a whole candidate set, rather than one per candidate.
	TrackArtistsFor(ctx context.Context, trackIDs []uuid.UUID) (map[uuid.UUID][]Artist, error)
	// TracksFor is the batch read a listing uses: a page of songs is one query
	// rather than one per row.
	TracksFor(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]Track, error)
	SetTrackArtists(ctx context.Context, id uuid.UUID, names []string) error
	TrackAlbums(ctx context.Context, id uuid.UUID) ([]Album, error)
	TrackAlbumsFor(ctx context.Context, trackIDs []uuid.UUID) (map[uuid.UUID][]Album, error)
	SetTrackAlbums(ctx context.Context, id uuid.UUID, titles []string) error
	// TrackArtwork is the cover's path on this server, empty when none is known.
	// The room manager needs it for the queue rows, which show the artwork.
	TrackArtwork(ctx context.Context, id uuid.UUID) (string, error)
	EnsureArtist(ctx context.Context, name string) (uuid.UUID, error)
	EnsureAlbum(ctx context.Context, title string, artists []string) (uuid.UUID, error)
	// SetTrackUnverified marks the rendition a loose match attached to a track
	// as the one to be checked; uuid.Nil says the track's source is settled.
	SetTrackUnverified(ctx context.Context, trackID, variantID uuid.UUID) error
	// RejectUnverified takes a loose match's rendition away from its track,
	// because somebody said it is not this song, and says which one it was
	// (uuid.Nil when there was none). Its file record goes with it.
	RejectUnverified(ctx context.Context, trackID uuid.UUID) (uuid.UUID, error)
	// RecordMatchCheck, AnswerMatchCheck and VariantConfirmed keep the
	// questions put about sources and their answers (see matchchecks.go).
	RecordMatchCheck(ctx context.Context, check *MatchCheck) error
	AnswerMatchCheck(ctx context.Context, trackID, variantID, userID uuid.UUID, correct bool) error
	AssignmentsBy(ctx context.Context, userID uuid.UUID) ([]Assignment, error)
	ResetAssignment(ctx context.Context, trackID, variantID uuid.UUID) error
	TracksChecked(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]bool, error)
	VariantConfirmed(ctx context.Context, variantID uuid.UUID) (bool, error)
	// RecordArtistAlias and ArtistAliasesFor keep how platforms credit artists
	// under other names (see aliases.go).
	RecordArtistAlias(ctx context.Context, artistKey, artist, providerName, aliasKey, alias string) error
	ArtistAliasesFor(ctx context.Context, artistKeys []string) (map[string][]ArtistAlias, error)
}

// VariantRepo stores provider renditions, unique per (provider, provider id).
type VariantRepo interface {
	CreateVariant(ctx context.Context, v *Variant) error
	Variant(ctx context.Context, id uuid.UUID) (*Variant, error)
	VariantByProviderTrack(ctx context.Context, provider, providerTrackID string) (*Variant, error)
	VariantsForTrack(ctx context.Context, trackID uuid.UUID) ([]Variant, error)
	SetVariantTrack(ctx context.Context, variantID, trackID uuid.UUID) error
}

// SourceRepo reads what the reserved ranking slots resolve against: who
// uploaded a track's variants, and how they have been voted on.
type SourceRepo interface {
	VariantUploaders(ctx context.Context, trackID uuid.UUID) (map[uuid.UUID]VariantUploader, error)
	VariantVoteCounts(ctx context.Context, trackID uuid.UUID) (map[uuid.UUID]VariantVoteCount, error)
}

// MediaRepo maps variants to finished files on disk.
type MediaRepo interface {
	UpsertMediaFile(ctx context.Context, m *MediaFile) error
	// SetMediaLoudness and MediaWithoutLoudness are the loudness each stored
	// file is levelled with: written once measured, and the files still to do.
	SetMediaLoudness(ctx context.Context, variantID uuid.UUID, lufs float64) error
	MediaWithoutLoudness(ctx context.Context, limit int) ([]MediaFile, error)
	MediaFile(ctx context.Context, variantID uuid.UUID) (*MediaFile, error)
	// TrackFileDurationMs is the length of the file the track last played
	// from; ErrNotFound when none is stored.
	TrackFileDurationMs(ctx context.Context, trackID uuid.UUID) (int64, error)
	MediaFileBySHA256(ctx context.Context, sha256 string) (*MediaFile, error)
	DeleteMediaFile(ctx context.Context, variantID uuid.UUID) error
	MediaFiles(ctx context.Context) ([]MediaFile, error)
	// MediaFilesFor is the batch read a listing uses: which of a set of
	// renditions already have a file on disk, in one query rather than one
	// per row.
	MediaFilesFor(ctx context.Context, variantIDs []uuid.UUID) (map[uuid.UUID]MediaFile, error)
	// TouchMediaFile records that a file was served, which is what the LRU
	// eviction order is based on.
	TouchMediaFile(ctx context.Context, variantID uuid.UUID, at time.Time) error
	// MediaBytes is the total size of the media cache.
	MediaBytes(ctx context.Context) (int64, error)
	// MediaRetention lists the stored provider renditions with what the
	// retention policy needs to know about each: its track's newest listen, how
	// many people have played it, and whether it is pinned by a playlist or a
	// favourite.
	MediaRetention(ctx context.Context) ([]MediaRetentionRow, error)
	// MediaEvictionCandidates lists only the files an eviction has to remove to
	// free excessBytes, least recently served first: an eviction reads the rows
	// it will delete rather than the whole cache. A rendition fetched from a
	// provider can be fetched again; one that came off this disk - an upload, a
	// file from the local library - is somebody's only copy and is never
	// listed.
	MediaEvictionCandidates(ctx context.Context, excessBytes int64) ([]MediaFile, error)
}

// UserRepo stores accounts.
type UserRepo interface {
	CreateUser(ctx context.Context, u *User) error
	User(ctx context.Context, id uuid.UUID) (*User, error)
	UserByUsername(ctx context.Context, username string) (*User, error)
	// CountUsers is how many accounts the server holds.
	CountUsers(ctx context.Context) (int, error)
	// ClaimGuest turns a guest account into an ordinary one, in place: it
	// takes the username and password and stops being a guest, keeping its id
	// and so everything that hangs off it. ErrConflict when the name is taken,
	// ErrNotFound when the account is not a guest.
	ClaimGuest(ctx context.Context, id uuid.UUID, username, passwordHash string) error
	// MergeUser moves everything one account holds onto another and deletes
	// the first. Where both hold the same thing, the one being kept wins.
	MergeUser(ctx context.Context, from, into uuid.UUID) error
	// DeleteAbandonedGuests removes guest accounts with no session left: a
	// visitor who never came back, and nothing they could sign in to.
	DeleteAbandonedGuests(ctx context.Context) (int, error)
	// SetSearchPlatforms replaces the platforms a search asks by default; an
	// empty list clears the preference.
	SetSearchPlatforms(ctx context.Context, userID uuid.UUID, platforms []string) error
}

// SessionRepo stores bearer-token sessions.
type SessionRepo interface {
	CreateSession(ctx context.Context, s *Session) error
	Session(ctx context.Context, tokenHash string) (*Session, error)
	DeleteSession(ctx context.Context, tokenHash string) error
	DeleteExpiredSessions(ctx context.Context, now time.Time) (int, error)
	// ExtendSession moves a session's expiry.
	ExtendSession(ctx context.Context, tokenHash string, expiresAt time.Time) error
	// CreateGatePass and GatePassUser keep the passes a private server gives
	// the devices of people with accounts (gatepasses.go).
	CreateGatePass(ctx context.Context, passHash string, userID uuid.UUID) error
	GatePassUser(ctx context.Context, passHash string) (uuid.UUID, error)
}

// FavoriteRepo stores per-user track favorites and their saved ratings. Ratings are integer tenths (1..50).
type FavoriteRepo interface {
	AddFavorite(ctx context.Context, userID, trackID uuid.UUID, rating ...int) error
	RemoveFavorite(ctx context.Context, userID, trackID uuid.UUID) error
	Favorites(ctx context.Context, userID uuid.UUID) ([]uuid.UUID, error)
	FavoriteRatings(ctx context.Context, userID uuid.UUID) (map[uuid.UUID]int, error)
	// SetFavoriteChoice records whether a rated song is a favourite: "auto"
	// (4 stars and up are), "yes" or "no". A song not rated yet is added.
	SetFavoriteChoice(ctx context.Context, userID, trackID uuid.UUID, choice string) error
	FavoriteChoices(ctx context.Context, userID uuid.UUID) (map[uuid.UUID]string, error)
}

// Favourite choices.
const (
	FavouriteAuto = "auto"
	FavouriteYes  = "yes"
	FavouriteNo   = "no"
)

// ValidFavouriteChoice reports whether a choice is one of the three.
func ValidFavouriteChoice(choice string) bool {
	return choice == FavouriteAuto || choice == FavouriteYes || choice == FavouriteNo
}

// RankingRepo stores each user's ordered provider preference.
type RankingRepo interface {
	SetRanking(ctx context.Context, userID uuid.UUID, providers []string) error
	Ranking(ctx context.Context, userID uuid.UUID) ([]string, error)
	AllRankings(ctx context.Context) (map[uuid.UUID][]string, error)
}

// Vote is one room member's score for the track playing in that room.
type Vote struct {
	RoomID    string
	TrackID   uuid.UUID
	MemberID  string
	UserID    *uuid.UUID
	Score     float64
	CreatedAt time.Time
}

// VoteRepo stores room votes so they outlive the room.
type VoteRepo interface {
	// SaveVote records (or replaces) a member's vote for a track in a room.
	SaveVote(ctx context.Context, v *Vote) error
	// TrackVotes lists every vote a track received in a room.
	TrackVotes(ctx context.Context, roomID string, trackID uuid.UUID) ([]Vote, error)
	// TrackVoteStats returns the vote count and mean score for a track
	// across all rooms.
	TrackVoteStats(ctx context.Context, trackID uuid.UUID) (int, float64, error)
}

var (
	_ TrackRepo    = (*DB)(nil)
	_ VariantRepo  = (*DB)(nil)
	_ MediaRepo    = (*DB)(nil)
	_ UserRepo     = (*DB)(nil)
	_ SessionRepo  = (*DB)(nil)
	_ FavoriteRepo = (*DB)(nil)
	_ RankingRepo  = (*DB)(nil)
	_ VoteRepo     = (*DB)(nil)
	_ PlaylistRepo = (*DB)(nil)
)

// DB is the SQLite-backed store. It implements every repository interface.
type DB struct {
	db *sql.DB
	// root is the storage directory this database lives in. Media paths are
	// stored relative to it, so that moving the directory - to another disk,
	// to another machine - moves the library with it instead of leaving every
	// row pointing at where it used to be.
	root string
}

// execer is satisfied by *sql.DB and *sql.Tx.
type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// dbMaxConns is the size of the connection pool a file database gets. SQLite
// admits one writer at a time, so this is really a reader budget: enough to
// keep requests moving alongside the writer, few enough that writes do not
// spend their time waiting on each other.
const dbMaxConns = 8

// Open opens the SQLite database at path and applies pending migrations.
// path is a filesystem path, ":memory:", or a full DSN such as
// "file:test?mode=memory&cache=shared".
func Open(path string) (*DB, error) {
	if path == "" {
		return nil, errors.New("store: empty database path")
	}

	dsn := path
	memory := path == ":memory:" || strings.Contains(path, "mode=memory")
	switch {
	case path == ":memory:":
		dsn = "file::memory:?cache=shared"
	case memory:
		// keep the caller's DSN
	case !strings.HasPrefix(path, "file:"):
		if dir := filepath.Dir(path); dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return nil, fmt.Errorf("store: create database directory: %w", err)
			}
		}
		dsn = "file:" + path
	}

	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	// _txlock=immediate begins every transaction holding the write lock. A
	// deferred one that reads and then writes is refused outright under WAL
	// (SQLITE_BUSY_SNAPSHOT) when another writer committed in between, and the
	// busy timeout cannot wait that out; taken up front, the lock is what the
	// timeout waits for.
	dsn += sep + "_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_txlock=immediate"
	if !memory {
		// WAL commits still fsync unless synchronous is relaxed, and the library
		// is rewritten constantly by matching, downloads and uploads; NORMAL
		// spares each commit a full flush. The page cache and mmap sizes are
		// what those repeated reads are served from instead of the file.
		dsn += "&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)" +
			"&_pragma=cache_size(-16000)&_pragma=mmap_size(268435456)"
	}

	sqlDB, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("store: open %s: %w", path, err)
	}
	if memory {
		// An in-memory database lives inside its connections; a single
		// pooled connection keeps it alive and consistent.
		sqlDB.SetMaxOpenConns(1)
	} else {
		// database/sql otherwise opens as many connections as callers ask for,
		// and SQLite admits one writer at a time: a crowd of them only becomes
		// lock contention. A small pool lets readers run while the writer does,
		// which is what WAL makes cheap.
		sqlDB.SetMaxOpenConns(dbMaxConns)
		sqlDB.SetMaxIdleConns(dbMaxConns)
	}

	ctx := context.Background()
	if err := sqlDB.PingContext(ctx); err != nil {
		sqlDB.Close()
		return nil, fmt.Errorf("store: ping %s: %w", path, err)
	}

	d := &DB{db: sqlDB, root: storageRoot(path, memory)}
	if err := d.migrate(ctx); err != nil {
		sqlDB.Close()
		return nil, err
	}
	return d, nil
}

// Close releases the database.
func (d *DB) Close() error { return d.db.Close() }

// storageRoot is the directory a database path lives in, which is what media
// paths are stored relative to: the database sits at <storageDir>/musoak.db, so
// its own directory is the storage directory. An in-memory database has no
// directory, and neither has a path that names none - those keep their media
// paths exactly as they are given.
func storageRoot(path string, memory bool) string {
	if memory || path == "" {
		return ""
	}
	name := strings.TrimPrefix(path, "file:")
	if at := strings.IndexByte(name, '?'); at >= 0 {
		name = name[:at]
	}
	dir := filepath.Dir(name)
	if dir == "." {
		return ""
	}
	return dir
}

// schemaV21 adds the indexes the hot reads were missing. Each one backs a
// query that already exists: the candidate search orders by created_at, so its
// ORDER BY is answered from the index instead of sorting the whole table;
// uploads and imports look a media file up by content hash; an artist's albums
// join album_artists by artist; and the eviction subqueries filter variants by
// provider.
const schemaV21 = `
CREATE INDEX IF NOT EXISTS tracks_created ON tracks(created_at);
CREATE INDEX IF NOT EXISTS media_files_sha256 ON media_files(sha256);
CREATE INDEX IF NOT EXISTS album_artists_artist_id ON album_artists(artist_id);
CREATE INDEX IF NOT EXISTS variants_provider ON variants(provider);
`

// schemaV25 indexes the two tables retention reads per stored file. Its
// subqueries ask for a track's listens and favourites, and neither table had an
// index that leads with the track: every file was a scan of all history, and a
// grown library's sweep ran out its minute without sweeping anything.
const schemaV25 = `
CREATE INDEX IF NOT EXISTS play_history_track ON play_history(track_id, started_at_ms);
CREATE INDEX IF NOT EXISTS favorites_track ON favorites(track_id);
`

// addReleaseReadAt stamps a release with when its tracklist was last read. A
// release's completeness used to be inferred from counts, and a count that was
// never met - a listed track with nothing playable behind it, two entries that
// are one song - left the album "incomplete" for ever: every view of it read
// the provider again.
func addReleaseReadAt(ctx context.Context, tx *sql.Tx) error {
	return addColumnUnlessPresent(ctx, tx, "album_variants", "tracks_read_at", "INTEGER NOT NULL DEFAULT 0")
}

// addMediaLoudness is where each stored file's measured loudness is kept.
// Unknown is NULL: a file stored before this, or one ffmpeg could not measure,
// is measured later by the background pass, and played unlevelled until then.
// addGuestAccounts marks the accounts made for visitors who have not signed up.
// addUnverifiedMatches records which rendition of a track came from a loose
// match, so it can be offered for checking and taken away if it is wrong.
func addUnverifiedMatches(ctx context.Context, tx *sql.Tx) error {
	return addColumnUnlessPresent(ctx, tx, "tracks", "unverified_variant", "TEXT NOT NULL DEFAULT ''")
}

func addGuestAccounts(ctx context.Context, tx *sql.Tx) error {
	return addColumnUnlessPresent(ctx, tx, "users", "guest", "INTEGER NOT NULL DEFAULT 0")
}

func addMediaLoudness(ctx context.Context, tx *sql.Tx) error {
	return addColumnUnlessPresent(ctx, tx, "media_files", "loudness_lufs", "REAL")
}

type migration struct {
	version int
	name    string
	// sql is the migration's statements, or empty when apply holds them.
	sql string
	// apply is a migration that has to look before it acts: adding a column is
	// not idempotent in SQLite and testing for one is not expressible as DDL,
	// so a migration that adds a column asks pragma_table_info first. It runs
	// inside the migration's transaction, before sql when both are set.
	apply func(context.Context, *sql.Tx) error
}

// schemaV23 gives each owner an explicit playlist-list order. It is a table
// rather than a column so replaying older migrations in tests remains safe.
const schemaV23 = `
CREATE TABLE IF NOT EXISTS playlist_order (
    playlist_id TEXT PRIMARY KEY REFERENCES playlists(id) ON DELETE CASCADE,
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    sort_order INTEGER NOT NULL
);
INSERT OR IGNORE INTO playlist_order (playlist_id, user_id, sort_order)
SELECT p.id, p.user_id,
       (SELECT COUNT(*) FROM playlists p2 WHERE p2.user_id = p.user_id
        AND (p2.created_at > p.created_at OR (p2.created_at = p.created_at AND p2.id < p.id)))
FROM playlists p
JOIN users u ON u.id = p.user_id;
`

// migrations are append-only; never edit an applied migration.
var migrations = []migration{
	{version: 1, name: "initial schema", sql: schemaV1},
	{version: 2, name: "votes", sql: schemaV2},
	{version: 3, name: "media last use", sql: schemaV3},
	{version: 4, name: "playlists", sql: schemaV4},
	{version: 5, name: "albums and artists", sql: schemaV5},
	{version: 6, name: "artwork", sql: schemaV6},
	{version: 7, name: "external playlists", sql: schemaV7},
	{version: 8, name: "playlist artwork", sql: schemaV8},
	{version: 9, name: "playback state", sql: schemaV9},
	{version: 10, name: "uploads", sql: schemaV10},
	{version: 11, name: "source votes", sql: schemaV11},
	{version: 12, name: "profiles", sql: schemaV12},
	{version: 13, name: "friends and notifications", sql: schemaV13},
	{version: 14, name: "playlist visibility", sql: schemaV14},
	{version: 15, name: "one album tracklist", sql: schemaV15},
	{version: 16, name: "search platforms", sql: schemaV16},
	{version: 17, name: "icon version", sql: schemaV17},
	{version: 18, name: "play history", sql: schemaV18},
	{version: 19, name: "lyrics", sql: schemaV19},
	{version: 20, name: "media paths relative to the storage directory", sql: schemaV20},
	{version: 21, name: "read indexes", sql: schemaV21},
	{version: 22, name: "favorite ratings and decimal votes", sql: schemaV22},
	{version: 23, name: "playlist order", sql: schemaV23},
	{version: 24, name: "release kinds", apply: addReleaseKinds},
	{version: 25, name: "retention indexes", sql: schemaV25},
	{version: 26, name: "media loudness", apply: addMediaLoudness},
	{version: 27, name: "release read stamps", apply: addReleaseReadAt},
	{version: 28, name: "guest accounts", apply: addGuestAccounts},
	{version: 29, name: "unverified matches", apply: addUnverifiedMatches},
	{version: 30, name: "match checks", apply: addMatchChecks},
	{version: 31, name: "artist aliases", apply: addArtistAliases},
	{version: 32, name: "match check users", apply: addMatchCheckUsers},
	{version: 33, name: "favourite choices", apply: addFavouriteChoices},
	{version: 34, name: "gate passes", apply: addGatePasses},
	{version: 35, name: "account preferences", apply: addPrefs},
	{version: 36, name: "provider scans", apply: addScans},
	{version: 37, name: "requeue refused spotify scans", apply: requeueSpotifyScans},
}

// addFavouriteChoices separates a rating from being a favourite: a rated song
// is a favourite at 4 stars and up unless its person said otherwise.
func addFavouriteChoices(ctx context.Context, tx *sql.Tx) error {
	return addColumnUnlessPresent(ctx, tx, "favorites", "favourite", "TEXT NOT NULL DEFAULT 'auto'")
}

// addReleaseKinds records what a release is. An artist's page mixes records with
// the singles that came off them, and a single is not an album: the album list
// has to be able to tell them apart, and the singles are collected into one
// container album per artist rather than listed as records of their own.
//
// The variant column is empty for everything already stored - nobody said what
// those releases were - and an empty kind reads as "not known yet", which the
// next read of that release fills in. The album column defaults to "album",
// which is what every row already there is apart from the containers.
//
// The columns are added rather than the tables rebuilt, so a database that
// already knows what its releases are keeps knowing it when an older migration
// is replayed in a test: ADD COLUMN has no "unless it is already there" form, so
// each one is asked for first.
func addReleaseKinds(ctx context.Context, tx *sql.Tx) error {
	columns := []struct{ table, name, declaration string }{
		{"albums", "kind", "TEXT NOT NULL DEFAULT 'album'"},
		{"album_variants", "kind", "TEXT NOT NULL DEFAULT ''"},
	}
	for _, column := range columns {
		if err := addColumnUnlessPresent(ctx, tx, column.table, column.name, column.declaration); err != nil {
			return err
		}
	}
	return nil
}

// addColumnUnlessPresent adds a column to a table that does not have it. The
// names are this package's own constants, never anything a caller supplies.
func addColumnUnlessPresent(ctx context.Context, tx *sql.Tx, table, column, declaration string) error {
	var present int
	if err := tx.QueryRowContext(ctx,
		`SELECT count(*) FROM pragma_table_info('`+table+`') WHERE name = '`+column+`'`).Scan(&present); err != nil {
		return err
	}
	if present > 0 {
		return nil
	}
	if _, err := tx.ExecContext(ctx,
		`ALTER TABLE `+table+` ADD COLUMN `+column+` `+declaration); err != nil {
		return err
	}
	return nil
}

// schemaV22 stores favorite ratings in integer tenths and gives room votes
// REAL affinity while preserving existing integer scores.
const schemaV22 = `
CREATE TABLE favorites_new (
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    track_id TEXT NOT NULL REFERENCES tracks(id) ON DELETE CASCADE,
    created_at INTEGER NOT NULL,
    rating INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (user_id, track_id)
);
INSERT INTO favorites_new (user_id, track_id, created_at) SELECT user_id, track_id, created_at FROM favorites;
DROP TABLE favorites;
ALTER TABLE favorites_new RENAME TO favorites;
CREATE TABLE votes_new (
    room_id TEXT NOT NULL,
    track_id TEXT NOT NULL REFERENCES tracks(id) ON DELETE CASCADE,
    member_id TEXT NOT NULL,
    user_id TEXT REFERENCES users(id) ON DELETE SET NULL,
    score REAL NOT NULL,
    created_at INTEGER NOT NULL,
    PRIMARY KEY (room_id, track_id, member_id)
);
INSERT INTO votes_new (room_id, track_id, member_id, user_id, score, created_at)
SELECT room_id, track_id, member_id, user_id, score, created_at FROM votes;
DROP TABLE votes;
ALTER TABLE votes_new RENAME TO votes;
CREATE INDEX votes_track_id ON votes(track_id);
`

func (d *DB) migrate(ctx context.Context) error {
	if _, err := d.db.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS schema_migrations (
			version    INTEGER PRIMARY KEY,
			name       TEXT NOT NULL,
			applied_at INTEGER NOT NULL
		)`); err != nil {
		return fmt.Errorf("store: create schema_migrations: %w", err)
	}

	var current int
	if err := d.db.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&current); err != nil {
		return fmt.Errorf("store: read schema version: %w", err)
	}

	for _, m := range migrations {
		if m.version <= current {
			continue
		}
		err := d.withTx(ctx, func(tx *sql.Tx) error {
			if m.apply != nil {
				if err := m.apply(ctx, tx); err != nil {
					return err
				}
			}
			if m.sql != "" {
				if _, err := tx.ExecContext(ctx, m.sql); err != nil {
					return err
				}
			}
			_, err := tx.ExecContext(ctx,
				`INSERT INTO schema_migrations (version, name, applied_at) VALUES (?, ?, ?)`,
				m.version, m.name, time.Now().UnixMilli())
			return err
		})
		if err != nil {
			return fmt.Errorf("store: migration %d (%s): %w", m.version, m.name, err)
		}
	}
	return nil
}

func (d *DB) withTx(ctx context.Context, fn func(*sql.Tx) error) error {
	// A busy database is a timing problem, not a failure: another writer had the
	// lock. Trying again shortly is what SQLite's own busy handling does for
	// single statements, and it applies to transactions just as well.
	var err error
	for attempt := 0; attempt < busyAttempts; attempt++ {
		err = d.runTx(ctx, fn)
		if !isBusy(err) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(busyBackoff(attempt)):
		}
	}
	return err
}

func (d *DB) runTx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

// execRetry runs one write statement, waiting out a busy database.
func (d *DB) execRetry(ctx context.Context, query string, args ...any) (sql.Result, error) {
	var (
		result sql.Result
		err    error
	)
	for attempt := 0; attempt < busyAttempts; attempt++ {
		result, err = d.db.ExecContext(ctx, query, args...)
		if !isBusy(err) {
			return result, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(busyBackoff(attempt)):
		}
	}
	return result, err
}

// busyAttempts is how many times a write is retried while the database is busy,
// and busyBackoff how long to wait between tries. The driver already sits out
// busy_timeout inside each attempt, so a retry can cost seconds; two attempts
// bound a contending write at about ten seconds rather than the twenty the old
// budget allowed.
const busyAttempts = 2

func busyBackoff(attempt int) time.Duration {
	return time.Duration(20*(1<<attempt)) * time.Millisecond
}

// isBusy reports whether the database was locked by another writer. The driver
// is the one that decides, and it says so in the message.
func isBusy(err error) bool {
	if err == nil {
		return false
	}
	// The driver's own code, not its words: 5 is SQLITE_BUSY and 6
	// SQLITE_LOCKED, and an extended code keeps the primary one in its low byte.
	var coded interface{ Code() int }
	if errors.As(err, &coded) {
		switch coded.Code() & 0xff {
		case 5, 6:
			return true
		}
		return false
	}
	return false
}

// mapErr translates driver errors into the package's sentinels.
func mapErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	var coded interface{ Code() int }
	if errors.As(err, &coded) {
		// 19 = SQLITE_CONSTRAINT, 1555 = PK, 2067 = UNIQUE, 787 = FK.
		switch coded.Code() {
		case 19, 1555, 2067, 787:
			return fmt.Errorf("%w: %v", ErrConflict, err)
		}
	}
	return err
}

// isNotFound and isConflict let the collection code branch on the sentinels
// while the driver errors are still a single value away.
func isNotFound(err error) bool { return errors.Is(mapErr(err), ErrNotFound) }

func isConflict(err error) bool { return errors.Is(mapErr(err), ErrConflict) }

func parseUUID(s string) (uuid.UUID, error) {
	id, err := uuid.Parse(s)
	if err != nil {
		return uuid.Nil, fmt.Errorf("store: bad uuid %q: %w", s, err)
	}
	return id, nil
}

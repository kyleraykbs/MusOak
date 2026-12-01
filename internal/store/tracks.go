package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

// schemaV1 is the initial schema. Timestamps are unix milliseconds.
const schemaV1 = `
CREATE TABLE tracks (
    id          TEXT PRIMARY KEY,
    title       TEXT NOT NULL,
    duration_ms INTEGER NOT NULL DEFAULT 0,
    created_at  INTEGER NOT NULL
);

CREATE TABLE artists (
    id   TEXT PRIMARY KEY,
    name TEXT NOT NULL UNIQUE
);

CREATE TABLE albums (
    id    TEXT PRIMARY KEY,
    title TEXT NOT NULL UNIQUE
);

CREATE TABLE track_artists (
    track_id  TEXT NOT NULL REFERENCES tracks(id) ON DELETE CASCADE,
    artist_id TEXT NOT NULL REFERENCES artists(id) ON DELETE CASCADE,
    position  INTEGER NOT NULL,
    PRIMARY KEY (track_id, artist_id)
);

CREATE TABLE track_albums (
    track_id TEXT NOT NULL REFERENCES tracks(id) ON DELETE CASCADE,
    album_id TEXT NOT NULL REFERENCES albums(id) ON DELETE CASCADE,
    position INTEGER NOT NULL,
    PRIMARY KEY (track_id, album_id)
);

CREATE TABLE variants (
    id                TEXT PRIMARY KEY,
    track_id          TEXT NOT NULL REFERENCES tracks(id) ON DELETE CASCADE,
    provider          TEXT NOT NULL,
    provider_track_id TEXT NOT NULL,
    title             TEXT NOT NULL,
    artists_json      TEXT NOT NULL DEFAULT '[]',
    album             TEXT NOT NULL DEFAULT '',
    duration_ms       INTEGER NOT NULL DEFAULT 0,
    downloadable      INTEGER NOT NULL DEFAULT 0,
    isrc              TEXT NOT NULL DEFAULT '',
    created_at        INTEGER NOT NULL,
    UNIQUE (provider, provider_track_id)
);

CREATE INDEX variants_track_id ON variants(track_id);
CREATE INDEX variants_isrc ON variants(isrc) WHERE isrc <> '';

CREATE TABLE media_files (
    variant_id    TEXT PRIMARY KEY REFERENCES variants(id) ON DELETE CASCADE,
    path          TEXT NOT NULL,
    sha256        TEXT NOT NULL,
    duration_ms   INTEGER NOT NULL,
    bytes         INTEGER NOT NULL,
    downloaded_at INTEGER NOT NULL
);

CREATE TABLE users (
    id            TEXT PRIMARY KEY,
    username      TEXT NOT NULL UNIQUE,
    password_hash TEXT NOT NULL,
    created_at    INTEGER NOT NULL
);

CREATE TABLE sessions (
    token_hash TEXT PRIMARY KEY,
    user_id    TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    created_at INTEGER NOT NULL,
    expires_at INTEGER NOT NULL
);

CREATE INDEX sessions_user_id ON sessions(user_id);

CREATE TABLE favorites (
    user_id    TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    track_id   TEXT NOT NULL REFERENCES tracks(id) ON DELETE CASCADE,
    created_at INTEGER NOT NULL,
    PRIMARY KEY (user_id, track_id)
);

CREATE TABLE provider_rankings (
    user_id  TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    provider TEXT NOT NULL,
    position INTEGER NOT NULL,
    PRIMARY KEY (user_id, provider)
);
`

// CreateTrack inserts t, generating ID and CreatedAt when unset.
func (d *DB) CreateTrack(ctx context.Context, t *Track) error {
	if t.ID == uuid.Nil {
		t.ID = uuid.New()
	}
	if t.CreatedAt.IsZero() {
		t.CreatedAt = time.Now()
	}
	_, err := d.db.ExecContext(ctx,
		`INSERT INTO tracks (id, title, duration_ms, created_at) VALUES (?, ?, ?, ?)`,
		t.ID.String(), t.Title, t.DurationMs, t.CreatedAt.UnixMilli())
	return mapErr(err)
}

// Track returns the track by id.
func (d *DB) Track(ctx context.Context, id uuid.UUID) (*Track, error) {
	row := d.db.QueryRowContext(ctx,
		`SELECT `+trackColumns+` FROM tracks WHERE id = ?`, id.String())
	return scanTrack(row)
}

// TracksFor returns the tracks named by ids, keyed by id; an id that names no
// track has no entry. It is Track for a whole page, so rendering a list does
// not read the tracks one at a time.
func (d *DB) TracksFor(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]Track, error) {
	if len(ids) == 0 {
		return map[uuid.UUID]Track{}, nil
	}
	rows, err := d.db.QueryContext(ctx,
		`SELECT `+trackColumns+` FROM tracks WHERE id IN (`+placeholders(len(ids))+`)`,
		uuidStrings(ids)...)
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()

	out := make(map[uuid.UUID]Track, len(ids))
	for rows.Next() {
		track, err := scanTrack(rows)
		if err != nil {
			return nil, err
		}
		out[track.ID] = *track
	}
	return out, mapErr(rows.Err())
}

// TrackByISRC returns the canonical track owning a variant with this ISRC.
func (d *DB) TrackByISRC(ctx context.Context, isrc string) (*Track, error) {
	isrc = strings.ToUpper(strings.TrimSpace(isrc))
	if isrc == "" {
		return nil, ErrNotFound
	}
	row := d.db.QueryRowContext(ctx, `
		SELECT t.id, t.title, t.duration_ms, t.created_at, t.artwork_url, t.unverified_variant
		FROM tracks t
		JOIN variants v ON v.track_id = t.id
		WHERE v.isrc = ?
		ORDER BY t.created_at
		LIMIT 1`, isrc)
	return scanTrack(row)
}

// CandidateTracks lists tracks a new rendition could belong to: those whose
// duration is within tolerance, plus those whose duration is unknown. A
// non-positive durationMs disables the filter.
func (d *DB) CandidateTracks(ctx context.Context, durationMs, toleranceMs int64, limit int) ([]Track, error) {
	if limit <= 0 {
		limit = defaultCandidateLimit
	}
	// `duration_ms = 0 OR duration_ms BETWEEN low AND high` says the same thing
	// as `ABS(duration_ms - ?) <= ?` but the range can use an index where the
	// function cannot, and with tracks_created the ORDER BY is read from the
	// index rather than sorting the whole table into a temporary one.
	rows, err := d.db.QueryContext(ctx, `
		SELECT id, title, duration_ms, created_at, artwork_url, unverified_variant FROM tracks
		WHERE ? <= 0 OR duration_ms = 0 OR duration_ms BETWEEN ? AND ?
		ORDER BY created_at DESC
		LIMIT ?`, durationMs, durationMs-toleranceMs, durationMs+toleranceMs, limit)
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()

	var tracks []Track
	for rows.Next() {
		t, err := scanTrack(rows)
		if err != nil {
			return nil, err
		}
		tracks = append(tracks, *t)
	}
	return tracks, mapErr(rows.Err())
}

// DeleteTrack removes a canonical track that no rendition points at any more.
// It refuses to delete a track that still has variants, so a merge can never
// take the surviving renditions with it.
func (d *DB) DeleteTrack(ctx context.Context, id uuid.UUID) error {
	var variants int
	if err := d.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM variants WHERE track_id = ?`, id.String()).Scan(&variants); err != nil {
		return mapErr(err)
	}
	if variants > 0 {
		return fmt.Errorf("%w: track %s still has %d variants", ErrConflict, id, variants)
	}
	res, err := d.db.ExecContext(ctx, `DELETE FROM tracks WHERE id = ?`, id.String())
	if err != nil {
		return mapErr(err)
	}
	return rowsAffectedOrNotFound(res)
}

// defaultCandidateLimit bounds how many tracks a match attempt scores.
const defaultCandidateLimit = 500

// trackColumns is the column list every track query shares; scanning reads
// artwork along with the rest.
const trackColumns = `id, title, duration_ms, created_at, artwork_url, unverified_variant`

func scanTrack(row rowScanner) (*Track, error) {
	var (
		t          Track
		id         string
		created    int64
		unverified string
	)
	if err := row.Scan(&id, &t.Title, &t.DurationMs, &created, &t.ArtworkURL, &unverified); err != nil {
		return nil, mapErr(err)
	}
	var err error
	if t.ID, err = parseUUID(id); err != nil {
		return nil, err
	}
	if unverified != "" {
		// A value that is not an id is a mark nobody can act on: read as none.
		if parsed, parseErr := uuid.Parse(unverified); parseErr == nil {
			t.UnverifiedVariant = parsed
		}
	}
	t.CreatedAt = time.UnixMilli(created).UTC()
	return &t, nil
}

// SetTrackDuration stores the canonical duration, e.g. after media is probed.
func (d *DB) SetTrackDuration(ctx context.Context, id uuid.UUID, durationMs int64) error {
	res, err := d.db.ExecContext(ctx,
		`UPDATE tracks SET duration_ms = ? WHERE id = ?`, durationMs, id.String())
	if err != nil {
		return mapErr(err)
	}
	return rowsAffectedOrNotFound(res)
}

// EnsureArtist returns the id of name, creating it if needed.
func (d *DB) EnsureArtist(ctx context.Context, name string) (uuid.UUID, error) {
	return ensureArtist(ctx, d.db, name)
}

// ensureArtist returns the canonical artist of a name, creating it when it is
// new. Names are matched once normalised - lowercased, whitespace collapsed -
// because providers disagree about casing and spacing for the same artist, and a
// library holding both "Pink Floyd" and "PINK FLOYD" holds two artists who each
// have half the songs. The stored row keeps the spelling it was created with.
func ensureArtist(ctx context.Context, q execer, name string) (uuid.UUID, error) {
	normalized := strings.ToLower(strings.Join(strings.Fields(name), " "))
	var id string
	err := q.QueryRowContext(ctx,
		`SELECT id FROM artists WHERE lower(trim(name)) = ? LIMIT 1`, normalized).Scan(&id)
	if err == nil {
		return parseUUID(id)
	}
	if !isNotFound(err) {
		return uuid.Nil, mapErr(err)
	}
	if _, err := q.ExecContext(ctx,
		`INSERT OR IGNORE INTO artists (id, name) VALUES (?, ?)`, uuid.NewString(), strings.TrimSpace(name)); err != nil {
		return uuid.Nil, mapErr(err)
	}
	if err := q.QueryRowContext(ctx, `SELECT id FROM artists WHERE name = ?`, strings.TrimSpace(name)).Scan(&id); err != nil {
		return uuid.Nil, mapErr(err)
	}
	return parseUUID(id)
}

// scanArtist reads one artist row.
func scanArtist(row rowScanner) (Artist, error) {
	var (
		artist Artist
		idStr  string
	)
	if err := row.Scan(&idStr, &artist.Name, &artist.ArtworkURL); err != nil {
		return Artist{}, mapErr(err)
	}
	var err error
	if artist.ID, err = parseUUID(idStr); err != nil {
		return Artist{}, err
	}
	return artist, nil
}

// scanArtists reads a whole artist result set, in the order the query gave.
func scanArtists(rows interface {
	Next() bool
	Scan(dest ...any) error
	Err() error
}) ([]Artist, error) {
	var artists []Artist
	for rows.Next() {
		artist, err := scanArtist(rows)
		if err != nil {
			return nil, err
		}
		artists = append(artists, artist)
	}
	return artists, mapErr(rows.Err())
}

// uuidStrings renders ids as the string arguments a query takes.
func uuidStrings(ids []uuid.UUID) []any {
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id.String()
	}
	return args
}

// TrackArtists lists a track's artists in credit order.
func (d *DB) TrackArtists(ctx context.Context, id uuid.UUID) ([]Artist, error) {
	rows, err := d.db.QueryContext(ctx, `
		SELECT a.id, a.name, a.artwork_url
		FROM artists a
		JOIN track_artists ta ON ta.artist_id = a.id
		WHERE ta.track_id = ?
		ORDER BY ta.position`, id.String())
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()
	return scanArtists(rows)
}

// TrackArtistsFor lists many tracks' artists at once, in credit order, keyed by
// track id; a track with no credits has no entry. It is TrackArtists for a
// whole candidate set: scoring a search hit against the library must not cost a
// query per candidate.
func (d *DB) TrackArtistsFor(ctx context.Context, trackIDs []uuid.UUID) (map[uuid.UUID][]Artist, error) {
	if len(trackIDs) == 0 {
		return map[uuid.UUID][]Artist{}, nil
	}
	rows, err := d.db.QueryContext(ctx, `
		SELECT ta.track_id, a.id, a.name, a.artwork_url
		FROM track_artists ta
		JOIN artists a ON a.id = ta.artist_id
		WHERE ta.track_id IN (`+placeholders(len(trackIDs))+`)
		ORDER BY ta.track_id, ta.position`, uuidStrings(trackIDs)...)
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()

	out := make(map[uuid.UUID][]Artist, len(trackIDs))
	for rows.Next() {
		var (
			ownerStr, idStr string
			artist          Artist
		)
		if err := rows.Scan(&ownerStr, &idStr, &artist.Name, &artist.ArtworkURL); err != nil {
			return nil, mapErr(err)
		}
		owner, err := parseUUID(ownerStr)
		if err != nil {
			return nil, err
		}
		if artist.ID, err = parseUUID(idStr); err != nil {
			return nil, err
		}
		out[owner] = append(out[owner], artist)
	}
	return out, mapErr(rows.Err())
}

// TrackAlbumsFor lists many tracks' albums at once, in credit order, keyed by
// track id; a track with no albums has no entry. The batch form of TrackAlbums.
func (d *DB) TrackAlbumsFor(ctx context.Context, trackIDs []uuid.UUID) (map[uuid.UUID][]Album, error) {
	if len(trackIDs) == 0 {
		return map[uuid.UUID][]Album{}, nil
	}
	rows, err := d.db.QueryContext(ctx, `
		SELECT ta.track_id, al.id, al.title
		FROM track_albums ta
		JOIN albums al ON al.id = ta.album_id
		WHERE ta.track_id IN (`+placeholders(len(trackIDs))+`)
		ORDER BY ta.track_id, ta.position`, uuidStrings(trackIDs)...)
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()

	out := make(map[uuid.UUID][]Album, len(trackIDs))
	for rows.Next() {
		var (
			ownerStr, idStr string
			album           Album
		)
		if err := rows.Scan(&ownerStr, &idStr, &album.Title); err != nil {
			return nil, mapErr(err)
		}
		owner, err := parseUUID(ownerStr)
		if err != nil {
			return nil, err
		}
		if album.ID, err = parseUUID(idStr); err != nil {
			return nil, err
		}
		out[owner] = append(out[owner], album)
	}
	return out, mapErr(rows.Err())
}

// TrackAlbums lists a track's albums in order.
func (d *DB) TrackAlbums(ctx context.Context, id uuid.UUID) ([]Album, error) {
	rows, err := d.db.QueryContext(ctx, `
		SELECT al.id, al.title
		FROM albums al
		JOIN track_albums ta ON ta.album_id = al.id
		WHERE ta.track_id = ?
		ORDER BY ta.position`, id.String())
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()

	var albums []Album
	for rows.Next() {
		var (
			a     Album
			idStr string
		)
		if err := rows.Scan(&idStr, &a.Title); err != nil {
			return nil, mapErr(err)
		}
		if a.ID, err = parseUUID(idStr); err != nil {
			return nil, err
		}
		albums = append(albums, a)
	}
	return albums, mapErr(rows.Err())
}

// SetTrackArtists replaces a track's artist credits.
func (d *DB) SetTrackArtists(ctx context.Context, id uuid.UUID, names []string) error {
	return d.withTx(ctx, func(tx *sql.Tx) error {
		if err := ensureTrackExists(ctx, tx, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM track_artists WHERE track_id = ?`, id.String()); err != nil {
			return mapErr(err)
		}
		for i, name := range names {
			artistID, err := ensureArtist(ctx, tx, name)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO track_artists (track_id, artist_id, position) VALUES (?, ?, ?)`,
				id.String(), artistID.String(), i); err != nil {
				return mapErr(err)
			}
		}
		return nil
	})
}

// SetTrackAlbums replaces a track's album credits. The track's own artists
// name the albums, so a credit creates a real album identity rather than a
// nameless one.
func (d *DB) SetTrackAlbums(ctx context.Context, id uuid.UUID, titles []string) error {
	artists, err := d.TrackArtists(ctx, id)
	if err != nil {
		return err
	}
	artistNames := artistNamesOf(artists)

	return d.withTx(ctx, func(tx *sql.Tx) error {
		if err := ensureTrackExists(ctx, tx, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM track_albums WHERE track_id = ?`, id.String()); err != nil {
			return mapErr(err)
		}
		for i, title := range titles {
			albumID, err := ensureAlbum(ctx, tx, title, artistNames)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO track_albums (track_id, album_id, position) VALUES (?, ?, ?)`,
				id.String(), albumID.String(), i); err != nil {
				return mapErr(err)
			}
		}
		return nil
	})
}

// ensureAlbum creates or finds the album for a title by artists inside a
// transaction.
func ensureAlbum(ctx context.Context, q txLike, title string, artists []string) (uuid.UUID, error) {
	titleKey, artistKey := albumIdentity(title, artists)

	var existing string
	err := q.QueryRowContext(ctx,
		`SELECT id FROM albums WHERE title_key = ? AND artist_key = ?`, titleKey, artistKey).Scan(&existing)
	switch {
	case err == nil:
		id, parseErr := parseUUID(existing)
		if parseErr != nil {
			return uuid.Nil, parseErr
		}
		if err := attachAlbumArtists(ctx, q, id, artists); err != nil {
			return uuid.Nil, err
		}
		return id, nil
	case !isNotFound(err):
		return uuid.Nil, mapErr(err)
	}

	id := uuid.New()
	if _, err := q.ExecContext(ctx,
		`INSERT INTO albums (id, title, title_key, artist_key, created_at) VALUES (?, ?, ?, ?, ?)`,
		id.String(), title, titleKey, artistKey, time.Now().UnixMilli()); err != nil {
		return uuid.Nil, mapErr(err)
	}
	if err := attachAlbumArtists(ctx, q, id, artists); err != nil {
		return uuid.Nil, err
	}
	return id, nil
}

func artistNamesOf(artists []Artist) []string {
	names := make([]string, 0, len(artists))
	for _, artist := range artists {
		names = append(names, artist.Name)
	}
	return names
}

func ensureTrackExists(ctx context.Context, q execer, id uuid.UUID) error {
	var count int
	if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM tracks WHERE id = ?`, id.String()).Scan(&count); err != nil {
		return mapErr(err)
	}
	if count == 0 {
		return ErrNotFound
	}
	return nil
}

func rowsAffectedOrNotFound(res sql.Result) error {
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// SetTrackUnverified marks (or, with uuid.Nil, clears) the loose match on a
// track.
func (d *DB) SetTrackUnverified(ctx context.Context, trackID, variantID uuid.UUID) error {
	value := ""
	if variantID != uuid.Nil {
		value = variantID.String()
	}
	res, err := d.db.ExecContext(ctx, `UPDATE tracks SET unverified_variant = ? WHERE id = ?`, value, trackID.String())
	if err != nil {
		return mapErr(err)
	}
	return rowsAffectedOrNotFound(res)
}

// RejectUnverified removes the loosely matched rendition from a track and
// clears the mark, in one transaction. The variant's file record goes with it;
// the file itself is the caller's to remove, since the store does not own the
// disk.
func (d *DB) RejectUnverified(ctx context.Context, trackID uuid.UUID) (uuid.UUID, error) {
	var rejected uuid.UUID
	err := d.withTx(ctx, func(tx *sql.Tx) error {
		var value string
		if err := tx.QueryRowContext(ctx, `SELECT unverified_variant FROM tracks WHERE id = ?`, trackID.String()).Scan(&value); err != nil {
			return mapErr(err)
		}
		if value == "" {
			return nil
		}
		if _, err := tx.ExecContext(ctx, `UPDATE tracks SET unverified_variant = '' WHERE id = ?`, trackID.String()); err != nil {
			return mapErr(err)
		}
		parsed, err := uuid.Parse(value)
		if err != nil {
			return nil
		}
		// Only a rendition that is still this track's: a merge or a later
		// pick may have moved it, and then it is not this mark's to delete.
		res, err := tx.ExecContext(ctx, `DELETE FROM variants WHERE id = ? AND track_id = ?`, value, trackID.String())
		if err != nil {
			return mapErr(err)
		}
		if n, _ := res.RowsAffected(); n > 0 {
			rejected = parsed
		}
		return nil
	})
	return rejected, err
}

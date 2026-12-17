package store

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/google/uuid"
	"path/filepath"
	"strings"
)

// schemaV3 records when a rendition was last served, which is what the LRU
// eviction of the media cache is ordered by.
const schemaV3 = `
ALTER TABLE media_files ADD COLUMN accessed_at INTEGER NOT NULL DEFAULT 0;
UPDATE media_files SET accessed_at = downloaded_at;
`

// mediaColumns is the column list every media_files query shares.
// schemaV20 stores media paths relative to the storage directory. A file that
// lives in the media directory is recorded as "media/<name>": the database then
// describes the library rather than the disk it happened to sit on, and moving
// the directory moves the files with it. Paths that are already relative - and
// ones outside the media directory - are left alone.
const schemaV20 = `
UPDATE media_files
   SET path = 'media/' || substr(path, instr(path, '/media/') + 7)
 WHERE path LIKE '/%' AND instr(path, '/media/') > 0;
`

const mediaColumns = `variant_id, path, sha256, duration_ms, bytes, downloaded_at, accessed_at, loudness_lufs`

// pathIn is a media path as it is stored: relative to the storage directory,
// so the directory can move without the database pointing at where it was. A
// path outside the directory is not ours to rewrite, and is kept as it is.
func (d *DB) pathIn(path string) string {
	if d.root == "" || path == "" || !filepath.IsAbs(path) {
		return path
	}
	rel, err := filepath.Rel(d.root, path)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
		return path
	}
	return rel
}

// pathOut is a stored path as the filesystem needs it: relative paths are
// joined to the storage directory. An absolute path - one written before paths
// were relative, or one that lives outside the directory - is returned as it is.
func (d *DB) pathOut(path string) string {
	if d.root == "" || path == "" || filepath.IsAbs(path) {
		return path
	}
	return filepath.Join(d.root, path)
}

func (d *DB) scanMediaFile(row rowScanner) (*MediaFile, error) {
	var (
		m          MediaFile
		variantID  string
		downloaded int64
		accessed   int64
		loudness   sql.NullFloat64
	)
	if err := row.Scan(&variantID, &m.Path, &m.SHA256, &m.DurationMs, &m.Bytes, &downloaded, &accessed, &loudness); err != nil {
		return nil, mapErr(err)
	}
	m.LoudnessLUFS, m.LoudnessKnown = loudness.Float64, loudness.Valid
	var err error
	if m.VariantID, err = parseUUID(variantID); err != nil {
		return nil, err
	}
	m.DownloadedAt = time.UnixMilli(downloaded).UTC()
	m.AccessedAt = time.UnixMilli(accessed).UTC()
	m.Path = d.pathOut(m.Path)
	return &m, nil
}

// UpsertMediaFile records (or refreshes) the finished file for a variant.
func (d *DB) UpsertMediaFile(ctx context.Context, m *MediaFile) error {
	if m.DownloadedAt.IsZero() {
		m.DownloadedAt = time.Now()
	}
	if m.AccessedAt.IsZero() {
		m.AccessedAt = m.DownloadedAt
	}
	// A file replaced is measured again: the loudness written is this file's,
	// or unknown, never the one it replaced.
	var loudness any
	if m.LoudnessKnown {
		loudness = m.LoudnessLUFS
	}
	_, err := d.db.ExecContext(ctx, `
		INSERT INTO media_files (variant_id, path, sha256, duration_ms, bytes, downloaded_at, accessed_at, loudness_lufs)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (variant_id) DO UPDATE SET
			path = excluded.path,
			sha256 = excluded.sha256,
			duration_ms = excluded.duration_ms,
			bytes = excluded.bytes,
			downloaded_at = excluded.downloaded_at,
			accessed_at = excluded.accessed_at,
			loudness_lufs = excluded.loudness_lufs`,
		m.VariantID.String(), d.pathIn(m.Path), m.SHA256, m.DurationMs, m.Bytes,
		m.DownloadedAt.UnixMilli(), m.AccessedAt.UnixMilli(), loudness)
	return mapErr(err)
}

// SetMediaLoudness records a stored file's measured loudness.
func (d *DB) SetMediaLoudness(ctx context.Context, variantID uuid.UUID, lufs float64) error {
	res, err := d.db.ExecContext(ctx,
		`UPDATE media_files SET loudness_lufs = ? WHERE variant_id = ?`, lufs, variantID.String())
	if err != nil {
		return mapErr(err)
	}
	return rowsAffectedOrNotFound(res)
}

// MediaWithoutLoudness lists up to limit stored files nobody has measured yet,
// most recently served first: the songs people are playing are levelled first.
func (d *DB) MediaWithoutLoudness(ctx context.Context, limit int) ([]MediaFile, error) {
	return d.queryMediaFiles(ctx,
		`SELECT `+mediaColumns+` FROM media_files WHERE loudness_lufs IS NULL ORDER BY accessed_at DESC LIMIT ?`, limit)
}

// MediaFile returns the file record for a variant.
func (d *DB) MediaFile(ctx context.Context, variantID uuid.UUID) (*MediaFile, error) {
	row := d.db.QueryRowContext(ctx,
		`SELECT `+mediaColumns+` FROM media_files WHERE variant_id = ?`, variantID.String())
	return d.scanMediaFile(row)
}

// MediaFileBySHA256 finds a finished file by content hash; it is how imports
// recognise content they already have.
func (d *DB) MediaFileBySHA256(ctx context.Context, sha256 string) (*MediaFile, error) {
	row := d.db.QueryRowContext(ctx,
		`SELECT `+mediaColumns+` FROM media_files WHERE sha256 = ? LIMIT 1`, sha256)
	return d.scanMediaFile(row)
}

// DeleteMediaFile forgets the file record for a variant.
func (d *DB) DeleteMediaFile(ctx context.Context, variantID uuid.UUID) error {
	res, err := d.db.ExecContext(ctx,
		`DELETE FROM media_files WHERE variant_id = ?`, variantID.String())
	if err != nil {
		return mapErr(err)
	}
	return rowsAffectedOrNotFound(res)
}

// MediaFiles lists every finished file, oldest download first.
func (d *DB) MediaFiles(ctx context.Context) ([]MediaFile, error) {
	return d.queryMediaFiles(ctx, `SELECT `+mediaColumns+` FROM media_files ORDER BY downloaded_at`)
}

// MediaFilesFor returns the stored files of a set of renditions, keyed by
// variant id; a rendition with no file has no entry. It is MediaFile for a
// whole listing, so rendering one does not read the files one at a time.
func (d *DB) MediaFilesFor(ctx context.Context, variantIDs []uuid.UUID) (map[uuid.UUID]MediaFile, error) {
	if len(variantIDs) == 0 {
		return map[uuid.UUID]MediaFile{}, nil
	}
	rows, err := d.db.QueryContext(ctx,
		`SELECT `+mediaColumns+` FROM media_files
		 WHERE variant_id IN (`+placeholders(len(variantIDs))+`)`,
		uuidStrings(variantIDs)...)
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()

	out := make(map[uuid.UUID]MediaFile, len(variantIDs))
	for rows.Next() {
		file, err := d.scanMediaFile(rows)
		if err != nil {
			return nil, err
		}
		out[file.VariantID] = *file
	}
	return out, mapErr(rows.Err())
}

// evictableMedia is the WHERE clause for the files the quota is about: fetched
// from a provider, so there is a copy to fetch again, and not pinned. A track in
// anybody's playlist or favourites is kept for ever, "quota or not" - the same
// rule MediaRetention reads for the hourly sweep - so its files are neither
// offered for eviction nor counted against the quota: counted and not offered,
// a household whose playlists outgrow the quota would lose every other song the
// moment it arrived. It takes two arguments: LocalProvider, UploadProvider.
const evictableMedia = `variant_id IN (
			SELECT v.id FROM variants v
			WHERE v.provider NOT IN (?, ?)
			  AND NOT EXISTS (SELECT 1 FROM playlist_items pi WHERE pi.track_id = v.track_id)
			  AND NOT EXISTS (SELECT 1 FROM favorites f WHERE f.track_id = v.track_id))`

// MediaEvictionCandidates lists the files an eviction may remove, least
// recently served first, and only as many as it takes to cover excessBytes: the
// query sums sizes in that order and stops once the running total reaches the
// excess, so an eviction reads the rows it will delete rather than the whole
// cache. A non-positive excess asks for nothing.
func (d *DB) MediaEvictionCandidates(ctx context.Context, excessBytes int64) ([]MediaFile, error) {
	if excessBytes <= 0 {
		return nil, nil
	}
	return d.queryMediaFiles(ctx, `
		SELECT `+mediaColumns+` FROM (
			SELECT `+mediaColumns+`,
			       SUM(bytes) OVER (ORDER BY accessed_at, downloaded_at) AS freed
			FROM media_files
			WHERE `+evictableMedia+`
		)
		WHERE freed - bytes < ?
		ORDER BY accessed_at, downloaded_at`, LocalProvider, UploadProvider, excessBytes)
}

func (d *DB) queryMediaFiles(ctx context.Context, query string, args ...any) ([]MediaFile, error) {
	rows, err := d.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()

	var files []MediaFile
	for rows.Next() {
		file, err := d.scanMediaFile(rows)
		if err != nil {
			return nil, err
		}
		files = append(files, *file)
	}
	return files, mapErr(rows.Err())
}

// TouchMediaFile records a serve, so eviction keeps what is actually played.
func (d *DB) TouchMediaFile(ctx context.Context, variantID uuid.UUID, at time.Time) error {
	if at.IsZero() {
		at = time.Now()
	}
	res, err := d.db.ExecContext(ctx,
		`UPDATE media_files SET accessed_at = ? WHERE variant_id = ?`, at.UnixMilli(), variantID.String())
	if err != nil {
		return mapErr(err)
	}
	return rowsAffectedOrNotFound(res)
}

// MediaBytes is the size of the media cache: the renditions eviction may
// remove, which is what the quota is about. A file that came off this disk is
// not part of the cache and is not counted against it.
func (d *DB) MediaBytes(ctx context.Context) (int64, error) {
	var total *int64
	if err := d.db.QueryRowContext(ctx, `SELECT SUM(bytes) FROM media_files
		WHERE `+evictableMedia,
		LocalProvider, UploadProvider).Scan(&total); err != nil {
		return 0, mapErr(err)
	}
	if total == nil {
		return 0, nil
	}
	return *total, nil
}

// MediaRetentionRow is one stored rendition with what the retention policy needs
// to decide how long it stays: whether its track is in somebody's playlist or a
// favourite (kept for ever), when it was last played, and how many people have
// played it at all.
type MediaRetentionRow struct {
	MediaFile
	TrackID uuid.UUID
	// LastPlay is the newest recorded listen of the track, or zero when nobody
	// has listened to it.
	LastPlay time.Time
	// Listeners is how many distinct accounts have played the track ever.
	Listeners int
	// Pinned says the track is in a playlist or a favourite.
	Pinned bool
}

// MediaRetention lists every stored rendition whose provider is one this library
// cannot simply re-download for free, with the facts its retention depends on.
// Local files and uploads are left out: they are not fetched from anywhere, so
// there is no copy behind them to fetch again.
func (d *DB) MediaRetention(ctx context.Context) ([]MediaRetentionRow, error) {
	rows, err := d.db.QueryContext(ctx, `
		SELECT mf.variant_id, mf.path, mf.sha256, mf.duration_ms, mf.bytes,
		       mf.downloaded_at, mf.accessed_at,
		       v.track_id,
		       COALESCE((SELECT MAX(p.started_at_ms) FROM play_history p
		                  WHERE p.track_id = v.track_id), 0),
		       (SELECT COUNT(DISTINCT p.user_id) FROM play_history p
		         WHERE p.track_id = v.track_id),
		       (EXISTS (SELECT 1 FROM playlist_items pi WHERE pi.track_id = v.track_id)
		        OR EXISTS (SELECT 1 FROM favorites f WHERE f.track_id = v.track_id))
		FROM media_files mf
		JOIN variants v ON v.id = mf.variant_id
		WHERE v.provider NOT IN (?, ?)`,
		LocalProvider, UploadProvider)
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()

	var out []MediaRetentionRow
	for rows.Next() {
		var (
			row                          MediaRetentionRow
			variant                      string
			track                        string
			downloaded, accessed, played int64
			pinned                       bool
		)
		if err := rows.Scan(&variant, &row.Path, &row.SHA256, &row.DurationMs, &row.Bytes,
			&downloaded, &accessed, &track, &played, &row.Listeners, &pinned); err != nil {
			return nil, mapErr(err)
		}
		id, err := parseUUID(variant)
		if err != nil {
			return nil, err
		}
		row.VariantID = id
		if row.TrackID, err = parseUUID(track); err != nil {
			return nil, err
		}
		// Stored relative to the storage directory, like every other read of
		// this table: the sweep removes this path, and a relative one is only
		// the file when the process happens to be standing in that directory.
		row.Path = d.pathOut(row.Path)
		row.DownloadedAt = millisTime(downloaded)
		row.AccessedAt = millisTime(accessed)
		row.LastPlay = millisTime(played)
		row.Pinned = pinned
		out = append(out, row)
	}
	return out, mapErr(rows.Err())
}

// millisTime is a stored millisecond stamp as a time, with zero - "never" in
// every column this uses it for - left as the zero time rather than 1970.
func millisTime(value int64) time.Time {
	if value == 0 {
		return time.Time{}
	}
	return time.UnixMilli(value).UTC()
}

// TrackFileDurationMs is the length of the file a track most recently played
// from: what a room's clock should run to, since the file is what is heard.
// The provider's figure for the recording is often a few seconds off it - a
// video's intro, silence the store cut - and a room ending at the wrong time
// either cuts the song or leaves its listeners waiting. ErrNotFound when none
// of the track's renditions is stored.
func (d *DB) TrackFileDurationMs(ctx context.Context, trackID uuid.UUID) (int64, error) {
	var ms int64
	err := d.db.QueryRowContext(ctx, `
		SELECT m.duration_ms FROM media_files m JOIN variants v ON v.id = m.variant_id
		WHERE v.track_id = ? AND m.duration_ms > 0
		ORDER BY m.accessed_at DESC, m.downloaded_at DESC LIMIT 1`, trackID.String()).Scan(&ms)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	}
	return ms, err
}

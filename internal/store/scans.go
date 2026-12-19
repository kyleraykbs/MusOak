package store

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/google/uuid"
)

// Provider scans: which songs have been looked for on which platform, and when
// each platform was first seen here. A platform added later (Spotify, the day
// its key went in) has never been asked about the songs found before it; the
// library sweep asks it about each one once, and these are how it knows which
// it has asked about.
const schemaScans = `
CREATE TABLE IF NOT EXISTS provider_scans (
    track_id   TEXT NOT NULL REFERENCES tracks(id) ON DELETE CASCADE,
    provider   TEXT NOT NULL,
    scanned_at INTEGER NOT NULL,
    PRIMARY KEY (track_id, provider)
);
CREATE TABLE IF NOT EXISTS providers_seen (
    name          TEXT PRIMARY KEY,
    first_seen_at INTEGER NOT NULL
);
-- The platforms this server has had from the start are not new to any song:
-- the songs found before this table existed were found with them there.
INSERT OR IGNORE INTO providers_seen (name, first_seen_at) VALUES ('ytmusic', 0), ('youtube', 0);
`

func addScans(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, schemaScans)
	return err
}

// ProviderFirstSeen is when this server first had a platform, recording now
// for one it has not had before.
func (d *DB) ProviderFirstSeen(ctx context.Context, name string) (time.Time, error) {
	if _, err := d.db.ExecContext(ctx,
		`INSERT OR IGNORE INTO providers_seen (name, first_seen_at) VALUES (?, ?)`,
		name, time.Now().UnixMilli()); err != nil {
		return time.Time{}, mapErr(err)
	}
	var ms int64
	if err := d.db.QueryRowContext(ctx, `SELECT first_seen_at FROM providers_seen WHERE name = ?`, name).Scan(&ms); err != nil {
		return time.Time{}, mapErr(err)
	}
	return time.UnixMilli(ms), nil
}

// TracksToScan is up to limit songs found before `before` that have no
// rendition from the platform and have not been looked for on it.
func (d *DB) TracksToScan(ctx context.Context, providerName string, before time.Time, limit int) ([]uuid.UUID, error) {
	rows, err := d.db.QueryContext(ctx, `
SELECT t.id FROM tracks t
WHERE t.created_at < ?
  AND NOT EXISTS (SELECT 1 FROM variants v WHERE v.track_id = t.id AND v.provider = ?)
  AND NOT EXISTS (SELECT 1 FROM provider_scans s WHERE s.track_id = t.id AND s.provider = ?)
ORDER BY t.created_at DESC
LIMIT ?`, before.UnixMilli(), providerName, providerName, limit)
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()
	var out []uuid.UUID
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		id, err := uuid.Parse(raw)
		if err != nil {
			continue
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// MarkScanned records that a song has been looked for on a platform.
func (d *DB) MarkScanned(ctx context.Context, trackID uuid.UUID, providerName string) error {
	_, err := d.db.ExecContext(ctx, `
INSERT INTO provider_scans (track_id, provider, scanned_at) VALUES (?, ?, ?)
ON CONFLICT(track_id, provider) DO UPDATE SET scanned_at = excluded.scanned_at`,
		trackID.String(), providerName, time.Now().UnixMilli())
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	return mapErr(err)
}

// requeueSpotifyScans puts back the songs marked as asked of Spotify while it
// was refusing every request (2026-12-19): most were never asked at all.
// Those it did answer without a match are asked once more, which is cheap.
func requeueSpotifyScans(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `
DELETE FROM provider_scans WHERE provider = 'spotify'
  AND track_id NOT IN (SELECT track_id FROM variants WHERE provider = 'spotify')`)
	return err
}

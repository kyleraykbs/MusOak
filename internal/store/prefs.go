package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/google/uuid"
)

// Preferences: small settings an account keeps for itself, so every device it
// signs in on starts from them - how a radio mixes its sources, for one. Each
// is a JSON value under a key, and the server does not read them: they are the
// client's to shape.
const schemaPrefs = `
CREATE TABLE IF NOT EXISTS user_prefs (
    user_id    TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    key        TEXT NOT NULL,
    value      TEXT NOT NULL,
    updated_at INTEGER NOT NULL,
    PRIMARY KEY (user_id, key)
);
`

func addPrefs(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, schemaPrefs)
	return err
}

// Prefs is every preference an account keeps, by key.
func (d *DB) Prefs(ctx context.Context, userID uuid.UUID) (map[string]json.RawMessage, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT key, value FROM user_prefs WHERE user_id = ?`, userID.String())
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()
	out := map[string]json.RawMessage{}
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			return nil, err
		}
		out[key] = json.RawMessage(value)
	}
	return out, rows.Err()
}

// SetPref keeps one preference, replacing what was there.
func (d *DB) SetPref(ctx context.Context, userID uuid.UUID, key string, value json.RawMessage) error {
	_, err := d.db.ExecContext(ctx, `
INSERT INTO user_prefs (user_id, key, value, updated_at) VALUES (?, ?, ?, ?)
ON CONFLICT(user_id, key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
		userID.String(), key, string(value), time.Now().UnixMilli())
	return mapErr(err)
}

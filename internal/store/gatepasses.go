package store

import (
	"context"
	"database/sql"
	"time"

	"github.com/google/uuid"
)

// Gate passes: what a private server gives a device once somebody with an
// account is in on it, so that device is never asked for the server password
// again - not when its session expires, not after signing out, not after the
// password changes. A pass lets a device past the server password and nothing
// more; it signs nobody in. It goes with its account.
const schemaGatePasses = `
CREATE TABLE IF NOT EXISTS gate_passes (
    pass_hash  TEXT PRIMARY KEY,
    user_id    TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS gate_passes_user_id ON gate_passes(user_id);
`

func addGatePasses(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, schemaGatePasses)
	return err
}

// CreateGatePass stores a hashed gate pass for userID.
func (d *DB) CreateGatePass(ctx context.Context, passHash string, userID uuid.UUID) error {
	_, err := d.db.ExecContext(ctx,
		`INSERT INTO gate_passes (pass_hash, user_id, created_at) VALUES (?, ?, ?)`,
		passHash, userID.String(), time.Now().UnixMilli())
	return mapErr(err)
}

// GatePassUser is whose pass passHash is; ErrNotFound for none (or one whose
// account is gone).
func (d *DB) GatePassUser(ctx context.Context, passHash string) (uuid.UUID, error) {
	var id string
	err := d.db.QueryRowContext(ctx,
		`SELECT p.user_id FROM gate_passes p JOIN users u ON u.id = p.user_id WHERE p.pass_hash = ?`,
		passHash).Scan(&id)
	if err != nil {
		return uuid.Nil, mapErr(err)
	}
	return parseUUID(id)
}

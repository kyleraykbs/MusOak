package store

import (
	"context"
	"database/sql"
	"time"

	"github.com/google/uuid"
)

// Match checks: every time a song's source was put to somebody - a loose
// match, a file whose length disagreed with the song - and what they said, and
// every source somebody picked by hand.
//
// Two things read it. The length check asks whether a rendition has already
// been confirmed, so a file fetched again after the cache let it go does not
// ask the same question twice. And whoever tunes the loose matcher reads the
// answers against the scores: a threshold set from a household's own yeses
// and noes, rather than from guesses.

// Match check reasons.
const (
	CheckLoose  = "loose"  // attached by the loose matcher
	CheckLength = "length" // the fetched file's length disagreed with the song's
	CheckPicked = "picked" // somebody chose this source by hand
)

// MatchCheck is one question about a source, and its answer once there is one.
type MatchCheck struct {
	ID        int64
	TrackID   uuid.UUID
	VariantID uuid.UUID
	// UserID is who answered or picked; uuid.Nil for the server's own questions.
	UserID uuid.UUID
	Reason string
	// Score is the loose matcher's score, zero for the other reasons.
	Score float64
	// Detail is what a person tuning the matcher would want to read: what was
	// found, against what was asked for.
	Detail     string
	CreatedAt  time.Time
	AnsweredAt time.Time
	// Correct is nil until somebody has answered.
	Correct *bool
}

const matchChecksSchema = `
CREATE TABLE IF NOT EXISTS match_checks (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    track_id    TEXT NOT NULL REFERENCES tracks(id) ON DELETE CASCADE,
    variant_id  TEXT NOT NULL,
    reason      TEXT NOT NULL,
    score       REAL NOT NULL DEFAULT 0,
    detail      TEXT NOT NULL DEFAULT '',
    created_at  INTEGER NOT NULL,
    answered_at INTEGER NOT NULL DEFAULT 0,
    correct     INTEGER
);
CREATE INDEX IF NOT EXISTS match_checks_variant ON match_checks(variant_id);
CREATE INDEX IF NOT EXISTS match_checks_track ON match_checks(track_id);
`

func addMatchChecks(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, matchChecksSchema)
	return mapErr(err)
}

// addMatchCheckUsers records who answered, so a person can see (and undo)
// the songs whose source they settled.
func addMatchCheckUsers(ctx context.Context, tx *sql.Tx) error {
	return addColumnUnlessPresent(ctx, tx, "match_checks", "user_id", "TEXT NOT NULL DEFAULT ''")
}

func userKey(id uuid.UUID) string {
	if id == uuid.Nil {
		return ""
	}
	return id.String()
}

// RecordMatchCheck notes a question about a source (or, with Correct set, a
// choice that answers itself).
func (d *DB) RecordMatchCheck(ctx context.Context, check *MatchCheck) error {
	now := time.Now()
	if check.CreatedAt.IsZero() {
		check.CreatedAt = now
	}
	var correct any
	answered := int64(0)
	if check.Correct != nil {
		correct = boolInt(*check.Correct)
		if check.AnsweredAt.IsZero() {
			check.AnsweredAt = now
		}
		answered = check.AnsweredAt.UnixMilli()
	}
	res, err := d.db.ExecContext(ctx, `
		INSERT INTO match_checks (track_id, variant_id, user_id, reason, score, detail, created_at, answered_at, correct)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		check.TrackID.String(), check.VariantID.String(), userKey(check.UserID), check.Reason, check.Score, check.Detail,
		check.CreatedAt.UnixMilli(), answered, correct)
	if err != nil {
		return mapErr(err)
	}
	check.ID, _ = res.LastInsertId()
	return nil
}

// AnswerMatchCheck records somebody's answer about a track's source: every
// open question about that rendition is answered. With none open (the warning
// came from before this table) the answer is kept on its own.
func (d *DB) AnswerMatchCheck(ctx context.Context, trackID, variantID, userID uuid.UUID, correct bool) error {
	now := time.Now().UnixMilli()
	res, err := d.db.ExecContext(ctx, `
		UPDATE match_checks SET correct = ?, answered_at = ?, user_id = ?
		WHERE track_id = ? AND variant_id = ? AND answered_at = 0`,
		boolInt(correct), now, userKey(userID), trackID.String(), variantID.String())
	if err != nil {
		return mapErr(err)
	}
	if n, _ := res.RowsAffected(); n > 0 {
		return nil
	}
	return d.RecordMatchCheck(ctx, &MatchCheck{
		TrackID: trackID, VariantID: variantID, UserID: userID, Reason: "answer", Correct: &correct,
	})
}

// Assignment is a song whose source somebody settled: picked it, or said a
// match was right.
type Assignment struct {
	TrackID   uuid.UUID
	VariantID uuid.UUID
	// Reason is "picked" for a source chosen by hand, anything else for a
	// match confirmed.
	Reason     string
	AnsweredAt time.Time
}

// AssignmentsBy lists the songs a person settled whose source is still the one
// they settled on, newest first. Answers kept before the answerer was recorded
// carry nobody's name, and are listed for everybody: on a household server
// they are somebody's in the house, and hiding them hides them from everyone.
func (d *DB) AssignmentsBy(ctx context.Context, userID uuid.UUID) ([]Assignment, error) {
	rows, err := d.db.QueryContext(ctx, `
		SELECT c.track_id, c.variant_id, c.reason, MAX(c.answered_at)
		FROM match_checks c
		JOIN variants v ON v.id = c.variant_id AND v.track_id = c.track_id
		WHERE (c.user_id = ? OR c.user_id = '') AND c.correct = 1
		GROUP BY c.track_id, c.variant_id
		ORDER BY MAX(c.answered_at) DESC`, userKey(userID))
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()
	var out []Assignment
	for rows.Next() {
		var (
			trackID, variantID string
			assignment         Assignment
			answered           int64
		)
		if err := rows.Scan(&trackID, &variantID, &assignment.Reason, &answered); err != nil {
			return nil, mapErr(err)
		}
		assignment.TrackID, _ = uuid.Parse(trackID)
		assignment.VariantID, _ = uuid.Parse(variantID)
		assignment.AnsweredAt = time.UnixMilli(answered).UTC()
		out = append(out, assignment)
	}
	return out, mapErr(rows.Err())
}

// ResetAssignment undoes the answers that settled a song's source: they become
// open questions again, and the song is marked to be checked with that source,
// which still plays.
func (d *DB) ResetAssignment(ctx context.Context, trackID, variantID uuid.UUID) error {
	return d.withTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			UPDATE match_checks SET correct = NULL, answered_at = 0
			WHERE track_id = ? AND variant_id = ? AND correct = 1`, trackID.String(), variantID.String())
		if err != nil {
			return mapErr(err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		_, err = tx.ExecContext(ctx, `UPDATE tracks SET unverified_variant = ? WHERE id = ?`, variantID.String(), trackID.String())
		return mapErr(err)
	})
}

// TracksChecked reports which of these tracks have ever had their source put
// to somebody - a loose match, a length that disagreed, a source picked by
// hand. Those are the songs a menu offers to choose a source for again.
func (d *DB) TracksChecked(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]bool, error) {
	out := map[uuid.UUID]bool{}
	if len(ids) == 0 {
		return out, nil
	}
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id.String()
	}
	rows, err := d.db.QueryContext(ctx, `
		SELECT DISTINCT track_id FROM match_checks WHERE track_id IN (`+placeholders(len(ids))+`)`, args...)
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, mapErr(err)
		}
		if parsed, err := uuid.Parse(id); err == nil {
			out[parsed] = true
		}
	}
	return out, mapErr(rows.Err())
}

// VariantConfirmed reports whether somebody has said, or chosen, that this
// rendition is the right one.
func (d *DB) VariantConfirmed(ctx context.Context, variantID uuid.UUID) (bool, error) {
	var found int
	err := d.db.QueryRowContext(ctx, `
		SELECT 1 FROM match_checks WHERE variant_id = ? AND correct = 1 LIMIT 1`, variantID.String()).Scan(&found)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, mapErr(err)
	}
	return true, nil
}

// MatchChecks lists the questions asked, newest first, for whoever tunes the
// matcher.
func (d *DB) MatchChecks(ctx context.Context, limit int) ([]MatchCheck, error) {
	if limit <= 0 {
		limit = 500
	}
	rows, err := d.db.QueryContext(ctx, `
		SELECT id, track_id, variant_id, reason, score, detail, created_at, answered_at, correct
		FROM match_checks ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()
	var out []MatchCheck
	for rows.Next() {
		var (
			check              MatchCheck
			trackID, variantID string
			created, answered  int64
			correct            sql.NullInt64
		)
		if err := rows.Scan(&check.ID, &trackID, &variantID, &check.Reason, &check.Score, &check.Detail,
			&created, &answered, &correct); err != nil {
			return nil, mapErr(err)
		}
		check.TrackID, _ = uuid.Parse(trackID)
		check.VariantID, _ = uuid.Parse(variantID)
		check.CreatedAt = time.UnixMilli(created).UTC()
		if answered > 0 {
			check.AnsweredAt = time.UnixMilli(answered).UTC()
		}
		if correct.Valid {
			value := correct.Int64 == 1
			check.Correct = &value
		}
		out = append(out, check)
	}
	return out, mapErr(rows.Err())
}

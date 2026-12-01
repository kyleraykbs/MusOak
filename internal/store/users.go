package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// CreateUser inserts u, generating ID and CreatedAt when unset.
func (d *DB) CreateUser(ctx context.Context, u *User) error {
	if u.ID == uuid.Nil {
		u.ID = uuid.New()
	}
	if u.CreatedAt.IsZero() {
		u.CreatedAt = time.Now()
	}
	platforms, err := marshalSearchPlatforms(u.SearchPlatforms)
	if err != nil {
		return err
	}
	_, err = d.db.ExecContext(ctx,
		`INSERT INTO users (id, username, password_hash, display_name, icon_url, search_platforms, last_played_at, created_at, guest)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		u.ID.String(), u.Username, u.PasswordHash, u.DisplayName, u.IconURL, platforms, u.LastPlayedAt.UnixMilli(), u.CreatedAt.UnixMilli(), u.Guest)
	return mapErr(err)
}

const userColumns = `id, username, password_hash, display_name, icon_url, icon_version, search_platforms, last_played_at, created_at, guest`

// ClaimGuest turns a guest account into an ordinary one, in place.
func (d *DB) ClaimGuest(ctx context.Context, id uuid.UUID, username, passwordHash string) error {
	res, err := d.db.ExecContext(ctx,
		`UPDATE users SET username = ?, password_hash = ?, guest = 0 WHERE id = ? AND guest = 1`,
		username, passwordHash, id.String())
	if err != nil {
		return mapErr(err)
	}
	return rowsAffectedOrNotFound(res)
}

// mergeMoves is what one account hands to another when the two become one:
// each statement moves the rows that do not collide with one the kept account
// already has, and the delete of the old account then takes whatever was left
// behind (its own copy of a favourite both had, say) with it.
var mergeMoves = []string{
	`UPDATE OR IGNORE favorites SET user_id = :into WHERE user_id = :from`,
	`UPDATE playlists SET user_id = :into WHERE user_id = :from`,
	// The moved playlists go after the ones already there, in their own order.
	`UPDATE playlist_order SET user_id = :into,
	        sort_order = sort_order + 1 + COALESCE((SELECT MAX(sort_order) FROM playlist_order WHERE user_id = :into), 0)
	  WHERE user_id = :from`,
	`UPDATE uploads SET user_id = :into WHERE user_id = :from`,
	`UPDATE variants SET uploader_user_id = :into WHERE uploader_user_id = :from`,
	`UPDATE play_history SET user_id = :into WHERE user_id = :from`,
	`UPDATE votes SET user_id = :into WHERE user_id = :from`,
	`UPDATE OR IGNORE variant_votes SET user_id = :into WHERE user_id = :from`,
	`UPDATE OR IGNORE user_track_preference SET user_id = :into WHERE user_id = :from`,
	`UPDATE OR IGNORE playback_state SET user_id = :into WHERE user_id = :from`,
	// People: never a row that would pair the kept account with itself.
	`UPDATE OR IGNORE friendships SET user_id = :into WHERE user_id = :from AND friend_id <> :into`,
	`UPDATE OR IGNORE friendships SET friend_id = :into WHERE friend_id = :from AND user_id <> :into`,
	`UPDATE OR IGNORE user_ignores SET user_id = :into WHERE user_id = :from AND ignored_id <> :into`,
	`UPDATE OR IGNORE user_ignores SET ignored_id = :into WHERE ignored_id = :from AND user_id <> :into`,
	`UPDATE shares SET from_user = :into WHERE from_user = :from AND to_user <> :into`,
	`UPDATE shares SET to_user = :into WHERE to_user = :from AND from_user <> :into`,
	`UPDATE notifications SET user_id = :into WHERE user_id = :from`,
	// Tables with no foreign key to clear them when the account goes.
	`DELETE FROM play_history WHERE user_id = :from`,
	`DELETE FROM playback_state WHERE user_id = :from`,
	`DELETE FROM users WHERE id = :from`,
}

// MergeUser moves everything `from` holds onto `into` and deletes `from`.
func (d *DB) MergeUser(ctx context.Context, from, into uuid.UUID) error {
	if from == into {
		return nil
	}
	return d.withTx(ctx, func(tx *sql.Tx) error {
		for _, statement := range mergeMoves {
			if _, err := tx.ExecContext(ctx, statement,
				sql.Named("from", from.String()), sql.Named("into", into.String())); err != nil {
				return mapErr(err)
			}
		}
		return nil
	})
}

// DeleteAbandonedGuests removes guest accounts that have no session left.
func (d *DB) DeleteAbandonedGuests(ctx context.Context) (int, error) {
	var removed int
	err := d.withTx(ctx, func(tx *sql.Tx) error {
		const gone = `(SELECT id FROM users WHERE guest = 1 AND id NOT IN (SELECT user_id FROM sessions))`
		for _, statement := range []string{
			`DELETE FROM play_history WHERE user_id IN ` + gone,
			`DELETE FROM playback_state WHERE user_id IN ` + gone,
		} {
			if _, err := tx.ExecContext(ctx, statement); err != nil {
				return mapErr(err)
			}
		}
		res, err := tx.ExecContext(ctx, `DELETE FROM users WHERE guest = 1 AND id NOT IN (SELECT user_id FROM sessions)`)
		if err != nil {
			return mapErr(err)
		}
		n, err := res.RowsAffected()
		removed = int(n)
		return err
	})
	return removed, err
}

// ExtendSession moves a session's expiry.
func (d *DB) ExtendSession(ctx context.Context, tokenHash string, expiresAt time.Time) error {
	_, err := d.db.ExecContext(ctx,
		`UPDATE sessions SET expires_at = ? WHERE token_hash = ?`, expiresAt.UnixMilli(), tokenHash)
	return mapErr(err)
}

// User returns the account by id.
func (d *DB) User(ctx context.Context, id uuid.UUID) (*User, error) {
	return scanUser(d.db.QueryRowContext(ctx,
		`SELECT `+userColumns+` FROM users WHERE id = ?`, id.String()))
}

// UserByUsername returns the account by username.
func (d *DB) UserByUsername(ctx context.Context, username string) (*User, error) {
	return scanUser(d.db.QueryRowContext(ctx,
		`SELECT `+userColumns+` FROM users WHERE username = ?`, username))
}

func scanUser(row rowScanner) (*User, error) {
	var (
		u          User
		id         string
		searchRaw  string
		created    int64
		lastPlayed int64
	)
	if err := row.Scan(&id, &u.Username, &u.PasswordHash, &u.DisplayName, &u.IconURL, &u.IconVersion, &searchRaw, &lastPlayed, &created, &u.Guest); err != nil {
		return nil, mapErr(err)
	}
	var err error
	if u.ID, err = parseUUID(id); err != nil {
		return nil, err
	}
	if searchRaw != "" {
		if err := json.Unmarshal([]byte(searchRaw), &u.SearchPlatforms); err != nil {
			return nil, fmt.Errorf("store: bad search_platforms for user %s: %w", id, err)
		}
	}
	u.CreatedAt = time.UnixMilli(created).UTC()
	u.LastPlayedAt = time.UnixMilli(lastPlayed).UTC()
	return &u, nil
}

// CreateSession stores a hashed bearer token.
func (d *DB) CreateSession(ctx context.Context, s *Session) error {
	if s.CreatedAt.IsZero() {
		s.CreatedAt = time.Now()
	}
	_, err := d.db.ExecContext(ctx,
		`INSERT INTO sessions (token_hash, user_id, created_at, expires_at) VALUES (?, ?, ?, ?)`,
		s.TokenHash, s.UserID.String(), s.CreatedAt.UnixMilli(), s.ExpiresAt.UnixMilli())
	return mapErr(err)
}

// Session looks up a session by token hash. Expiry is the caller's business.
func (d *DB) Session(ctx context.Context, tokenHash string) (*Session, error) {
	var (
		s                  Session
		userID             string
		created, expiresAt int64
	)
	err := d.db.QueryRowContext(ctx,
		`SELECT token_hash, user_id, created_at, expires_at FROM sessions WHERE token_hash = ?`, tokenHash).
		Scan(&s.TokenHash, &userID, &created, &expiresAt)
	if err != nil {
		return nil, mapErr(err)
	}
	var err2 error
	if s.UserID, err2 = parseUUID(userID); err2 != nil {
		return nil, err2
	}
	s.CreatedAt = time.UnixMilli(created).UTC()
	s.ExpiresAt = time.UnixMilli(expiresAt).UTC()
	return &s, nil
}

// DeleteSession revokes a session (logout).
func (d *DB) DeleteSession(ctx context.Context, tokenHash string) error {
	res, err := d.db.ExecContext(ctx, `DELETE FROM sessions WHERE token_hash = ?`, tokenHash)
	if err != nil {
		return mapErr(err)
	}
	return rowsAffectedOrNotFound(res)
}

// DeleteExpiredSessions prunes sessions that expired at or before now.
func (d *DB) DeleteExpiredSessions(ctx context.Context, now time.Time) (int, error) {
	res, err := d.db.ExecContext(ctx, `DELETE FROM sessions WHERE expires_at <= ?`, now.UnixMilli())
	if err != nil {
		return 0, mapErr(err)
	}
	n, err := res.RowsAffected()
	return int(n), err
}

// AddFavorite upserts a favorite and its rating in integer tenths. A missing
// rating keeps compatibility with old callers and stores 0 (unrated).
func (d *DB) AddFavorite(ctx context.Context, userID, trackID uuid.UUID, ratings ...int) error {
	rating := 0
	if len(ratings) > 0 {
		rating = ratings[0]
	}
	if rating < 0 || rating > 50 {
		return fmt.Errorf("store: favorite rating must be between 0 and 50")
	}
	// No rating given is "keep it a favourite", not "rate it zero": favouriting
	// a song that is already rated leaves its rating where it was.
	conflict := `DO UPDATE SET rating = excluded.rating`
	if len(ratings) == 0 {
		conflict = `DO NOTHING`
	}
	_, err := d.db.ExecContext(ctx, `
		INSERT INTO favorites (user_id, track_id, created_at, rating) VALUES (?, ?, ?, ?)
		ON CONFLICT (user_id, track_id) `+conflict,
		userID.String(), trackID.String(), time.Now().UnixMilli(), rating)
	return mapErr(err)
}

// RemoveFavorite reports ErrNotFound when the favorite did not exist.
func (d *DB) RemoveFavorite(ctx context.Context, userID, trackID uuid.UUID) error {
	res, err := d.db.ExecContext(ctx,
		`DELETE FROM favorites WHERE user_id = ? AND track_id = ?`, userID.String(), trackID.String())
	if err != nil {
		return mapErr(err)
	}
	return rowsAffectedOrNotFound(res)
}

// Favorites lists a user's favorited track ids, newest first.
func (d *DB) Favorites(ctx context.Context, userID uuid.UUID) ([]uuid.UUID, error) {
	rows, err := d.db.QueryContext(ctx,
		`SELECT track_id FROM favorites WHERE user_id = ? ORDER BY created_at DESC`, userID.String())
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()

	var ids []uuid.UUID
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, mapErr(err)
		}
		parsed, err := parseUUID(id)
		if err != nil {
			return nil, err
		}
		ids = append(ids, parsed)
	}
	return ids, mapErr(rows.Err())
}

// FavoriteRatings returns ratings in integer tenths, with 0 for unrated rows.
func (d *DB) FavoriteRatings(ctx context.Context, userID uuid.UUID) (map[uuid.UUID]int, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT track_id, rating FROM favorites WHERE user_id = ?`, userID.String())
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()
	out := make(map[uuid.UUID]int)
	for rows.Next() {
		var raw string
		var rating int
		if err := rows.Scan(&raw, &rating); err != nil {
			return nil, mapErr(err)
		}
		id, err := parseUUID(raw)
		if err != nil {
			return nil, err
		}
		out[id] = rating
	}
	return out, mapErr(rows.Err())
}

// SetFavoriteChoice records whether a song is a favourite, adding it unrated
// when it was not there.
func (d *DB) SetFavoriteChoice(ctx context.Context, userID, trackID uuid.UUID, choice string) error {
	if !ValidFavouriteChoice(choice) {
		return fmt.Errorf("store: favourite must be auto, yes or no")
	}
	_, err := d.db.ExecContext(ctx, `
		INSERT INTO favorites (user_id, track_id, created_at, rating, favourite) VALUES (?, ?, ?, 0, ?)
		ON CONFLICT (user_id, track_id) DO UPDATE SET favourite = excluded.favourite`,
		userID.String(), trackID.String(), time.Now().UnixMilli(), choice)
	return mapErr(err)
}

// FavoriteChoices is each rated song's favourite choice.
func (d *DB) FavoriteChoices(ctx context.Context, userID uuid.UUID) (map[uuid.UUID]string, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT track_id, favourite FROM favorites WHERE user_id = ?`, userID.String())
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()
	out := make(map[uuid.UUID]string)
	for rows.Next() {
		var raw, choice string
		if err := rows.Scan(&raw, &choice); err != nil {
			return nil, mapErr(err)
		}
		id, err := parseUUID(raw)
		if err != nil {
			return nil, err
		}
		out[id] = choice
	}
	return out, mapErr(rows.Err())
}

// SetRanking replaces a user's ordered provider preference.
func (d *DB) SetRanking(ctx context.Context, userID uuid.UUID, providers []string) error {
	return d.withTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM provider_rankings WHERE user_id = ?`, userID.String()); err != nil {
			return mapErr(err)
		}
		for i, provider := range providers {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO provider_rankings (user_id, provider, position) VALUES (?, ?, ?)`,
				userID.String(), provider, i); err != nil {
				return mapErr(err)
			}
		}
		return nil
	})
}

// Ranking returns a user's provider order, empty when unranked.
func (d *DB) Ranking(ctx context.Context, userID uuid.UUID) ([]string, error) {
	rows, err := d.db.QueryContext(ctx, `
		SELECT provider FROM provider_rankings WHERE user_id = ? ORDER BY position`, userID.String())
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()

	var providers []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, mapErr(err)
		}
		providers = append(providers, p)
	}
	return providers, mapErr(rows.Err())
}

// AllRankings returns every user's provider order. It feeds the aggregate.
func (d *DB) AllRankings(ctx context.Context) (map[uuid.UUID][]string, error) {
	rows, err := d.db.QueryContext(ctx,
		`SELECT user_id, provider FROM provider_rankings ORDER BY user_id, position`)
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()

	out := make(map[uuid.UUID][]string)
	for rows.Next() {
		var userID, provider string
		if err := rows.Scan(&userID, &provider); err != nil {
			return nil, mapErr(err)
		}
		parsed, err := parseUUID(userID)
		if err != nil {
			return nil, err
		}
		out[parsed] = append(out[parsed], provider)
	}
	return out, mapErr(rows.Err())
}

package store

import (
	"context"
	"database/sql"
	"strings"
	"time"
)

// Artist aliases: how a platform credits an artist, learned from the sources
// people pick by hand and the loose matches they confirm.
//
// A platform's credit is often not the artist's name at all - a label channel
// ("DisneyMusicVEVO"), a fan upload's account, a spelling the platform settled
// on - and the matcher, comparing names, cannot know the two are the same. A
// person picking that upload for that artist's song is saying they are, and
// the next song by that artist is matched with that in mind.

const artistAliasesSchema = `
CREATE TABLE IF NOT EXISTS artist_aliases (
    artist_key TEXT NOT NULL,
    provider   TEXT NOT NULL,
    alias_key  TEXT NOT NULL,
    alias      TEXT NOT NULL,
    artist     TEXT NOT NULL,
    uses       INTEGER NOT NULL DEFAULT 1,
    updated_at INTEGER NOT NULL,
    PRIMARY KEY (artist_key, provider, alias_key)
);
CREATE INDEX IF NOT EXISTS artist_aliases_alias ON artist_aliases(alias_key);
`

func addArtistAliases(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, artistAliasesSchema)
	return mapErr(err)
}

// ArtistAlias is one learned credit: on Provider, Alias stands for Artist.
type ArtistAlias struct {
	Artist   string
	Provider string
	Alias    string
	Uses     int
}

// RecordArtistAlias learns (or counts once more) that a platform credits an
// artist under another name. Keys are the matcher's normalised forms, so the
// store does not have to know how names are compared.
func (d *DB) RecordArtistAlias(ctx context.Context, artistKey, artist, providerName, aliasKey, alias string) error {
	artistKey, aliasKey = strings.TrimSpace(artistKey), strings.TrimSpace(aliasKey)
	if artistKey == "" || aliasKey == "" || artistKey == aliasKey {
		return nil
	}
	_, err := d.db.ExecContext(ctx, `
		INSERT INTO artist_aliases (artist_key, provider, alias_key, alias, artist, uses, updated_at)
		VALUES (?, ?, ?, ?, ?, 1, ?)
		ON CONFLICT (artist_key, provider, alias_key) DO UPDATE SET
			uses = uses + 1, alias = excluded.alias, artist = excluded.artist, updated_at = excluded.updated_at`,
		artistKey, providerName, aliasKey, alias, artist, time.Now().UnixMilli())
	return mapErr(err)
}

// ArtistAliasesFor is every learned credit for these artists (by key), most
// used first.
func (d *DB) ArtistAliasesFor(ctx context.Context, artistKeys []string) (map[string][]ArtistAlias, error) {
	out := map[string][]ArtistAlias{}
	if len(artistKeys) == 0 {
		return out, nil
	}
	args := make([]any, len(artistKeys))
	for i, key := range artistKeys {
		args[i] = key
	}
	rows, err := d.db.QueryContext(ctx, `
		SELECT artist_key, artist, provider, alias, uses FROM artist_aliases
		WHERE artist_key IN (`+placeholders(len(artistKeys))+`)
		ORDER BY uses DESC, updated_at DESC`, args...)
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			key   string
			alias ArtistAlias
		)
		if err := rows.Scan(&key, &alias.Artist, &alias.Provider, &alias.Alias, &alias.Uses); err != nil {
			return nil, mapErr(err)
		}
		out[key] = append(out[key], alias)
	}
	return out, mapErr(rows.Err())
}

package auth

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kyleraykbs/MusOak/internal/config"
	"github.com/kyleraykbs/MusOak/internal/store"
)

func newTestService(t *testing.T, mutate func(*config.Config)) (*Service, *store.DB) {
	t.Helper()
	db, err := store.Open("file:auth-" + uuid.NewString() + "?mode=memory&cache=shared")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	cfg := config.Default()
	if mutate != nil {
		mutate(cfg)
	}
	return New(cfg, db, slog.New(slog.DiscardHandler)), db
}

func TestHashPasswordRoundTrip(t *testing.T) {
	const password = "correct horse battery staple"

	hash, err := HashPassword(password)
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	if !strings.HasPrefix(hash, "$argon2id$") {
		t.Errorf("hash = %q, want a PHC argon2id string", hash)
	}

	ok, err := VerifyPassword(password, hash)
	if err != nil || !ok {
		t.Fatalf("VerifyPassword = %v, %v", ok, err)
	}
	if ok, err := VerifyPassword("wrong", hash); err != nil || ok {
		t.Errorf("wrong password verified: %v, %v", ok, err)
	}

	other, err := HashPassword(password)
	if err != nil {
		t.Fatal(err)
	}
	if other == hash {
		t.Error("hashes must be salted")
	}

	for _, bad := range []string{"", "argon2id", "$argon2id$v=19$m=65536,t=3,p=2$notbase64!$x", "$bcrypt$v=1$m=1,t=1,p=1$aa$bb"} {
		if _, err := VerifyPassword(password, bad); err == nil {
			t.Errorf("VerifyPassword(%q) must fail", bad)
		}
	}
}

func TestRegisterAuthenticateLogout(t *testing.T) {
	svc, db := newTestService(t, nil)
	ctx := context.Background()

	user, token, err := svc.Register(ctx, "kyle", "hunter2hunter2")
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	if user.ID == uuid.Nil || token == "" {
		t.Fatalf("user = %+v, token = %q", user, token)
	}

	got, err := svc.Authenticate(ctx, token)
	if err != nil || got.ID != user.ID {
		t.Fatalf("Authenticate = %+v, %v", got, err)
	}

	// Only the hash of the token is stored.
	if _, err := db.Session(ctx, token); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("raw token must not be stored: %v", err)
	}
	if _, err := db.Session(ctx, HashToken(token)); err != nil {
		t.Errorf("hashed token lookup: %v", err)
	}

	if _, err := svc.Authenticate(ctx, "bogus"); !errors.Is(err, ErrInvalidToken) {
		t.Errorf("bogus token: err = %v", err)
	}

	if err := svc.Logout(ctx, token); err != nil {
		t.Fatalf("Logout: %v", err)
	}
	if _, err := svc.Authenticate(ctx, token); !errors.Is(err, ErrInvalidToken) {
		t.Errorf("token still valid after logout")
	}
}

func TestRegisterRespectsPolicy(t *testing.T) {
	svc, _ := newTestService(t, func(c *config.Config) { c.RegistrationOpen = false })
	if _, _, err := svc.Register(context.Background(), "kyle", "hunter2hunter2"); !errors.Is(err, ErrRegistrationClosed) {
		t.Fatalf("err = %v, want ErrRegistrationClosed", err)
	}
	if !svc.RegistrationOpen() {
		// RegistrationOpen reports the configured policy, not the outcome.
		t.Log("policy is closed, as configured")
	}
}

func TestRegisterValidation(t *testing.T) {
	svc, _ := newTestService(t, nil)
	ctx := context.Background()

	cases := map[string][2]string{
		"username too short": {"ab", "hunter2hunter2"},
		"username bad chars": {"not allowed!", "hunter2hunter2"},
		"password empty":     {"kyle", ""},
	}
	for name, creds := range cases {
		t.Run(name, func(t *testing.T) {
			if _, _, err := svc.Register(ctx, creds[0], creds[1]); !errors.Is(err, ErrInvalidInput) {
				t.Fatalf("err = %v, want ErrInvalidInput", err)
			}
		})
	}

	// Any non-empty password is accepted: one character is enough.
	if _, _, err := svc.Register(ctx, "one-char", "x"); err != nil {
		t.Fatalf("a one-character password was refused: %v", err)
	}
	if _, token, err := svc.Login(ctx, "one-char", "x"); err != nil || token == "" {
		t.Fatalf("logging in with a one-character password: %v", err)
	}

	if _, _, err := svc.Register(ctx, "kyle", "hunter2hunter2"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := svc.Register(ctx, "kyle", "hunter2hunter2"); !errors.Is(err, ErrUsernameTaken) {
		t.Fatalf("err = %v, want ErrUsernameTaken", err)
	}
}

func TestLogin(t *testing.T) {
	svc, db := newTestService(t, nil)
	ctx := context.Background()

	user, _, err := svc.Register(ctx, "kyle", "hunter2hunter2")
	if err != nil {
		t.Fatal(err)
	}

	got, token, err := svc.Login(ctx, "kyle", "hunter2hunter2")
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	if got.ID != user.ID || token == "" {
		t.Fatalf("Login = %+v, %q", got, token)
	}

	session, err := db.Session(ctx, HashToken(token))
	if err != nil {
		t.Fatalf("session: %v", err)
	}
	if ttl := time.Until(session.ExpiresAt); ttl < SessionTTL-time.Minute || ttl > SessionTTL+time.Minute {
		t.Errorf("session TTL = %v, want ~%v", ttl, SessionTTL)
	}

	if _, _, err := svc.Login(ctx, "kyle", "wrong password"); !errors.Is(err, ErrInvalidCredentials) {
		t.Errorf("wrong password: err = %v", err)
	}
	if _, _, err := svc.Login(ctx, "nobody", "whatever"); !errors.Is(err, ErrInvalidCredentials) {
		t.Errorf("unknown user: err = %v", err)
	}
}

func TestExpiredSessionIsRejectedAndPruned(t *testing.T) {
	svc, db := newTestService(t, nil)
	ctx := context.Background()

	user, _, err := svc.Register(ctx, "kyle", "hunter2hunter2")
	if err != nil {
		t.Fatal(err)
	}

	const token = "expired-token"
	err = db.CreateSession(ctx, &store.Session{
		TokenHash: HashToken(token),
		UserID:    user.ID,
		CreatedAt: time.Now().Add(-48 * time.Hour),
		ExpiresAt: time.Now().Add(-time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := svc.Authenticate(ctx, token); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("err = %v, want ErrInvalidToken", err)
	}
	if _, err := db.Session(ctx, HashToken(token)); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("expired session must be pruned, got %v", err)
	}
}

func TestIssuePrunesExpiredSessions(t *testing.T) {
	svc, db := newTestService(t, nil)
	ctx := context.Background()

	user, _, err := svc.Register(ctx, "kyle", "hunter2hunter2")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.CreateSession(ctx, &store.Session{
		TokenHash: "stale",
		UserID:    user.ID,
		CreatedAt: time.Now().Add(-48 * time.Hour),
		ExpiresAt: time.Now().Add(-time.Hour),
	}); err != nil {
		t.Fatal(err)
	}

	if _, _, err := svc.Login(ctx, "kyle", "hunter2hunter2"); err != nil {
		t.Fatalf("Login: %v", err)
	}
	if _, err := db.Session(ctx, "stale"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("stale session survived a login: %v", err)
	}
}

// brokenUserStore is a store that answers everything except the account read,
// which fails the way a database having a bad moment does.
type brokenUserStore struct {
	*store.DB
	err error
}

func (b *brokenUserStore) User(context.Context, uuid.UUID) (*store.User, error) {
	return nil, b.err
}

// A store that cannot read the account is not a bad token: reporting it as one
// turns a database being briefly unavailable into "sign in again" for every
// client holding a perfectly good token.
func TestAuthenticateKeepsStoreFailuresOutOfBadTokens(t *testing.T) {
	db, err := store.Open("file:auth-" + uuid.NewString() + "?mode=memory&cache=shared")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	broken := errors.New("database is on fire")
	svc := New(config.Default(), &brokenUserStore{DB: db, err: broken}, slog.New(slog.DiscardHandler))

	_, token, err := svc.Register(context.Background(), "kyle", "hunter2hunter2")
	if err != nil {
		t.Fatalf("Register: %v", err)
	}

	user, err := svc.Authenticate(context.Background(), token)
	if user != nil {
		t.Errorf("Authenticate = %+v, want no account", user)
	}
	if errors.Is(err, ErrInvalidToken) {
		t.Fatalf("a store failure was reported as an invalid token: %v", err)
	}
	if !errors.Is(err, broken) {
		t.Fatalf("err = %v, want the store's own failure", err)
	}

	// An account that is gone is an invalid token: a session row cannot
	// outlive its account (it cascades), so nothing else explains it.
	gone := New(config.Default(), &brokenUserStore{DB: db, err: store.ErrNotFound}, slog.New(slog.DiscardHandler))
	if _, err := gone.Authenticate(context.Background(), token); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("err = %v, want ErrInvalidToken", err)
	}
}

// A visitor gets an account of their own without signing up, and signing up
// later is the same account with a name and a password on it: what they made
// as a guest never has to move.
func TestGuestAccountIsClaimedInPlaceByRegistering(t *testing.T) {
	svc, db := newTestService(t, nil)
	ctx := context.Background()

	guest, guestToken, err := svc.Guest(ctx, "  Kitchen speaker ")
	if err != nil {
		t.Fatalf("Guest: %v", err)
	}
	if !guest.Guest || guest.DisplayName != "Kitchen speaker" || !strings.HasPrefix(guest.Username, "guest-") {
		t.Fatalf("guest account = %+v", guest)
	}
	if who, err := svc.Authenticate(ctx, guestToken); err != nil || who.ID != guest.ID || !who.Guest {
		t.Fatalf("the guest's own token does not name them: %+v, %v", who, err)
	}
	// Nothing signs in to a guest account, whatever is tried as its password.
	for _, password := range []string{"", "guest", guest.Username} {
		if _, _, err := svc.Login(ctx, guest.Username, password); !errors.Is(err, ErrInvalidCredentials) {
			t.Fatalf("a guest account was signed in to with %q: %v", password, err)
		}
	}
	track := &store.Track{Title: "kept"}
	if err := db.CreateTrack(ctx, track); err != nil {
		t.Fatal(err)
	}
	if err := db.AddFavorite(ctx, guest.ID, track.ID, 40); err != nil {
		t.Fatal(err)
	}

	user, token, err := svc.Register(ctx, "kyle", "hunter2", guest)
	if err != nil {
		t.Fatalf("Register as a guest: %v", err)
	}
	if user.ID != guest.ID || user.Guest || user.Username != "kyle" {
		t.Fatalf("the claimed account = %+v, want the guest's own id as an ordinary account", user)
	}
	if ratings, _ := db.FavoriteRatings(ctx, user.ID); ratings[track.ID] != 40 {
		t.Fatalf("the guest's favourite did not stay with the account: %v", ratings)
	}
	if _, err := svc.Authenticate(ctx, token); err != nil {
		t.Fatalf("the new token: %v", err)
	}
	if _, _, err := svc.Login(ctx, "kyle", "hunter2"); err != nil {
		t.Fatalf("the claimed account cannot be signed in to: %v", err)
	}
	// A name somebody has is still refused, and the guest stays a guest.
	other, _, err := svc.Guest(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if other.DisplayName != "Guest" {
		t.Fatalf("an unnamed guest is called %q", other.DisplayName)
	}
	if _, _, err := svc.Register(ctx, "kyle", "x", other); !errors.Is(err, ErrUsernameTaken) {
		t.Fatalf("a taken name was given to a guest: %v", err)
	}
	if still, err := db.User(ctx, other.ID); err != nil || !still.Guest {
		t.Fatalf("a refused sign-up changed the guest: %+v, %v", still, err)
	}
}

// Signing in to an account that already exists brings the guest's things onto
// it, the account's own winning where both have the same one.
func TestGuestAccountIsMergedIntoTheAccountSignedInTo(t *testing.T) {
	svc, db := newTestService(t, nil)
	ctx := context.Background()

	account, _, err := svc.Register(ctx, "kyle", "hunter2")
	if err != nil {
		t.Fatal(err)
	}
	guest, guestToken, err := svc.Guest(ctx, "phone")
	if err != nil {
		t.Fatal(err)
	}
	both := &store.Track{Title: "both have it"}
	onlyGuest := &store.Track{Title: "the guest's"}
	for _, track := range []*store.Track{both, onlyGuest} {
		if err := db.CreateTrack(ctx, track); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.AddFavorite(ctx, account.ID, both.ID, 50); err != nil {
		t.Fatal(err)
	}
	if err := db.AddFavorite(ctx, guest.ID, both.ID, 10); err != nil {
		t.Fatal(err)
	}
	if err := db.AddFavorite(ctx, guest.ID, onlyGuest.ID, 30); err != nil {
		t.Fatal(err)
	}
	mine := &store.Playlist{UserID: account.ID, Name: "mine"}
	theirs := &store.Playlist{UserID: guest.ID, Name: "made as a guest"}
	for _, playlist := range []*store.Playlist{mine, theirs} {
		if err := db.CreatePlaylist(ctx, playlist); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.RecordPlay(ctx, &store.PlayRecord{UserID: guest.ID, TrackID: onlyGuest.ID, StartedAt: time.Now(), PlayedMs: 1000}); err != nil {
		t.Fatal(err)
	}

	// A wrong password moves nothing.
	if _, _, err := svc.Login(ctx, "kyle", "wrong", guest); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("a wrong password signed in: %v", err)
	}
	if _, err := db.User(ctx, guest.ID); err != nil {
		t.Fatalf("a failed sign-in removed the guest: %v", err)
	}

	user, _, err := svc.Login(ctx, "kyle", "hunter2", guest)
	if err != nil {
		t.Fatalf("Login as a guest: %v", err)
	}
	if user.ID != account.ID {
		t.Fatalf("signed in as %s, want the account", user.ID)
	}
	ratings, err := db.FavoriteRatings(ctx, account.ID)
	if err != nil {
		t.Fatal(err)
	}
	if ratings[both.ID] != 50 {
		t.Errorf("the account's own rating was overwritten by the guest's: %d", ratings[both.ID])
	}
	if ratings[onlyGuest.ID] != 30 {
		t.Errorf("the guest's favourite did not come over: %v", ratings)
	}
	lists, err := db.PlaylistsForUser(ctx, account.ID)
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, list := range lists {
		names[list.Name] = true
	}
	if !names["mine"] || !names["made as a guest"] {
		t.Errorf("playlists after the merge = %v", names)
	}
	if plays, err := db.History(ctx, account.ID, 10); err != nil || len(plays) != 1 {
		t.Errorf("the guest's history did not come over: %v, %v", plays, err)
	}
	if _, err := db.User(ctx, guest.ID); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("the guest account outlived the merge: %v", err)
	}
	if _, err := svc.Authenticate(ctx, guestToken); !errors.Is(err, ErrInvalidToken) {
		t.Errorf("the guest's token still works: %v", err)
	}
}

// A guest account nobody can get back to is removed; one in use is kept, and
// its session is renewed rather than left to run out.
func TestGuestAccountsLiveAsLongAsTheirSession(t *testing.T) {
	svc, db := newTestService(t, nil)
	ctx := context.Background()
	now := time.Now()
	svc.now = func() time.Time { return now }

	gone, _, err := svc.Guest(ctx, "gone")
	if err != nil {
		t.Fatal(err)
	}
	kept, keptToken, err := svc.Guest(ctx, "kept")
	if err != nil {
		t.Fatal(err)
	}
	// Twenty days on, the second guest is still about: past half its session,
	// so the visit renews it.
	now = now.Add(20 * 24 * time.Hour)
	if _, err := svc.Authenticate(ctx, keptToken); err != nil {
		t.Fatal(err)
	}
	// Another twenty: the first guest's session has run out, the second's has not.
	now = now.Add(20 * 24 * time.Hour)
	if _, err := svc.Authenticate(ctx, keptToken); err != nil {
		t.Fatalf("a guest who kept visiting was signed out: %v", err)
	}
	// The next session anybody is issued clears out what cannot be reached.
	if _, _, err := svc.Guest(ctx, "new"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.User(ctx, gone.ID); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("a guest with no session left was kept: %v", err)
	}
	if _, err := db.User(ctx, kept.ID); err != nil {
		t.Errorf("a guest still in use was removed: %v", err)
	}
}

// An account's session in use is renewed too: a token kept by a client (the
// Discord bot's /link) lasts as long as it is used, not thirty days from the
// sign-in. One left alone for a month still runs out.
func TestASessionInUseIsRenewed(t *testing.T) {
	svc, _ := newTestService(t, nil)
	ctx := context.Background()
	now := time.Now()
	svc.now = func() time.Time { return now }

	_, used, err := svc.Register(ctx, "kept", "correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	_, idle, err := svc.Login(ctx, "kept", "correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	for range 4 {
		now = now.Add(20 * 24 * time.Hour)
		if _, err := svc.Authenticate(ctx, used); err != nil {
			t.Fatalf("a session in use ran out: %v", err)
		}
	}
	if _, err := svc.Authenticate(ctx, idle); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("a session nobody used for eighty days still works: %v", err)
	}
}

// A server that insists on a login hands out no guest accounts.
func TestGuestAccountsAreRefusedWhereLoginIsRequired(t *testing.T) {
	svc, _ := newTestService(t, func(cfg *config.Config) { cfg.RequireLogin = true })
	if _, _, err := svc.Guest(context.Background(), "x"); !errors.Is(err, ErrGuestsClosed) {
		t.Fatalf("Guest on a login-only server: %v", err)
	}
}

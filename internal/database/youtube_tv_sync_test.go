package database

import (
	"database/sql"
	"testing"
	"time"

	"github.com/aarondl/null/v9"
	"github.com/matryer/is"
)

func TestTVSyncMissingAccount(t *testing.T) {
	c := newTestClient(t)
	ctx := t.Context()
	if account, err := c.GetYouTubeTVSyncAccountByUserID(ctx, "missing"); account != nil || err != sql.ErrNoRows {
		t.Fatalf("missing account: %+v, %v", account, err)
	}
	for action, err := range map[string]error{
		"enable": c.SetYouTubeTVSyncAccountEnabled(ctx, "missing", true),
		"token":  c.UpdateYouTubeTVSyncLoungeToken(ctx, "missing", "screen", "TV", []byte("token"), "hash"),
		"state":  c.UpdateYouTubeTVSyncState(ctx, "missing", YouTubeTVSyncStateUpdate{}),
		"delete": c.DeleteYouTubeTVSyncAccount(ctx, "missing"),
	} {
		if err != sql.ErrNoRows {
			t.Errorf("%s: got %v, want sql.ErrNoRows", action, err)
		}
	}
}

func TestTVSyncStateSurvivesTokenRefreshButNotPairing(t *testing.T) {
	c := newTestClient(t)
	ctx := t.Context()
	seedTVAccount(t, c, "viewer")
	get := func() *YouTubeTVSyncAccount {
		t.Helper()
		account, err := c.GetYouTubeTVSyncAccountByUserID(ctx, "viewer")
		if err != nil {
			t.Fatal(err)
		}
		return account
	}
	original := get()
	now := time.Now().Truncate(time.Microsecond)
	if err := c.UpdateYouTubeTVSyncState(ctx, "viewer", YouTubeTVSyncStateUpdate{
		ConnectionState: "connected", LastConnectedAt: null.TimeFrom(now), LastEventAt: null.TimeFrom(now.Add(time.Second)),
		LastUserActivity: null.TimeFrom(now.Add(2 * time.Second)), LastVideoID: null.StringFrom("video"),
	}); err != nil {
		t.Fatal(err)
	}
	if err := c.UpdateYouTubeTVSyncState(ctx, "viewer", YouTubeTVSyncStateUpdate{
		ConnectionState: "error", StateReason: "offline", LastError: "timeout", LastDisconnectAt: null.TimeFrom(now.Add(3 * time.Second)),
	}); err != nil {
		t.Fatal(err)
	}
	if err := c.SetYouTubeTVSyncAccountEnabled(ctx, "viewer", false); err != nil {
		t.Fatal(err)
	}
	if err := c.UpdateYouTubeTVSyncLoungeToken(ctx, "viewer", "next", "Den", []byte("new"), "hash2"); err != nil {
		t.Fatal(err)
	}
	a := get()
	if a.SyncEnabled || a.ScreenID != "next" || a.ScreenName != "Den" || string(a.LoungeTokenEnc) != "new" || a.EncSecretHash != "hash2" ||
		a.ConnectionState != "error" || a.StateReason != "offline" || a.LastError != "timeout" || a.LastVideoID != null.StringFrom("video") ||
		!a.LastConnectedAt.Time.Equal(now) || !a.LastEventAt.Time.Equal(now.Add(time.Second)) ||
		!a.LastUserActivity.Time.Equal(now.Add(2*time.Second)) || !a.LastDisconnectAt.Time.Equal(now.Add(3*time.Second)) {
		t.Fatalf("unexpected account after refresh: %+v", a)
	}
	if err := c.UpsertYouTubeTVSyncCredentials(ctx, "viewer", "other", "TV", []byte("paired"), "hash3"); err != nil {
		t.Fatal(err)
	}
	a = get()
	if a.ID != original.ID || !a.CreatedAt.Equal(original.CreatedAt) || !a.SyncEnabled ||
		a.ScreenID != "other" || a.ScreenName != "TV" || string(a.LoungeTokenEnc) != "paired" || a.EncSecretHash != "hash3" {
		t.Fatalf("unexpected account after pairing: %+v", a)
	}
	cleared := null.TimeFromPtr(nil)
	if a.ConnectionState != "disconnected" || a.StateReason != "" || a.LastError != "" ||
		a.LastConnectedAt != cleared || a.LastEventAt != cleared || a.LastUserActivity != cleared ||
		a.LastDisconnectAt != cleared || a.LastVideoID != null.StringFromPtr(nil) {
		t.Fatalf("pairing did not reset state: %+v", a)
	}
}

func TestTVSyncLastSessionActivity(t *testing.T) {
	is, ctx := is.New(t), t.Context()
	c := newTestClient(t)
	_, err := c.conn.Exec(ctx, `INSERT INTO sessions(id, user_id, created_at, updated_at, expires_at, deleted, last_used) VALUES
		('old', 'viewer', now(), now(), now() + interval '1 day', false, '2020-01-01Z'),
		('live', 'viewer', now(), now(), now() + interval '1 day', false, '2021-01-01Z'),
		('expired', 'viewer', now(), now(), now() - interval '1 day', false, '2022-01-01Z'),
		('deleted', 'viewer', now(), now(), now() + interval '1 day', true, '2023-01-01Z'),
		('other', 'other', now(), now(), now() + interval '1 day', false, '2024-01-01Z')`)
	is.NoErr(err)
	last, err := c.GetUserLastSessionActivity(ctx, "viewer")
	is.NoErr(err)
	is.Equal(last, null.TimeFrom(time.Date(2021, 1, 1, 0, 0, 0, 0, time.UTC)))
	is.NoErr(c.DeleteSession(ctx, "live"))
	is.NoErr(c.DeleteSession(ctx, "old"))
	_, err = c.GetUserLastSessionActivity(ctx, "viewer")
	is.True(IsErrNotFound(err))
}

func TestTVSyncAccountListingCanReadCompleteWorkerSet(t *testing.T) {
	is, ctx := is.New(t), t.Context()
	c := newTestClient(t)
	_, err := c.conn.Exec(ctx, `WITH users_added AS (
		INSERT INTO users (id, username, created_at, updated_at)
		SELECT i::text, i::text, now(), now() - i * interval '1 second' FROM generate_series(1, 106) i
		RETURNING id, created_at, updated_at)
		INSERT INTO youtube_tv_sync_accounts (id, user_id, screen_id, lounge_token_enc, enc_secret_hash, created_at, updated_at, sync_enabled)
		SELECT id, id, id, 'encrypted', 'hash', created_at, updated_at, id <> '106' FROM users_added`)
	is.NoErr(err)
	for limit, want := range map[int]int{100: 100, 0: 105} {
		accounts, err := c.ListEnabledYouTubeTVSyncAccounts(ctx, limit)
		is.NoErr(err)
		is.Equal(len(accounts), want)
		is.Equal(accounts[0].UserID, "105") // oldest enabled account first
		is.Equal(accounts[0].LastUserActivity, null.TimeFromPtr(nil))
		is.Equal(accounts[0].LastVideoID, null.StringFromPtr(nil))
	}
}

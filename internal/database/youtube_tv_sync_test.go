package database

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/aarondl/null/v9"
	"github.com/cufee/feedlr-yt/internal/database/models"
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
	c := newTestClient(t)
	ctx := t.Context()
	seedTVAccount(t, c, "viewer")
	if last, err := c.GetUserLastSessionActivity(ctx, "viewer"); last.Valid || err != sql.ErrNoRows {
		t.Fatalf("missing session: %+v, %v", last, err)
	}
	session, err := c.CreateSession(ctx, &models.Session{UserID: null.StringFrom("viewer"), ExpiresAt: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	last, err := c.GetUserLastSessionActivity(ctx, "viewer")
	if err != nil || last != null.TimeFrom(session.LastUsed.UTC().Truncate(time.Microsecond)) {
		t.Fatalf("latest activity: %+v, %v", last, err)
	}
}

func TestTVSyncAccountListingCanReadCompleteWorkerSet(t *testing.T) {
	c := newTestClient(t)
	ctx := context.Background()
	for i := range 105 {
		id := fmt.Sprintf("user-%03d", i)
		if _, err := c.CreateUser(ctx, id, id); err != nil {
			t.Fatal(err)
		}
		if err := c.UpsertYouTubeTVSyncCredentials(ctx, id, id, "TV", []byte("encrypted"), "hash"); err != nil {
			t.Fatal(err)
		}
	}
	for limit, want := range map[int]int{100: 100, 0: 105, -1: 105} {
		accounts, err := c.ListEnabledYouTubeTVSyncAccounts(ctx, limit)
		if err != nil || len(accounts) != want {
			t.Fatalf("limit=%d: got %d, want %d: %v", limit, len(accounts), want, err)
		}
		for i, account := range accounts {
			if i > 0 && account.UpdatedAt.Before(accounts[i-1].UpdatedAt) {
				t.Fatalf("accounts not ordered by updated_at at index %d", i)
			}
			if account.LastUserActivity != null.TimeFromPtr(nil) || account.LastVideoID != null.StringFromPtr(nil) {
				t.Fatalf("expected explicit NULL state for %s", account.UserID)
			}
		}
	}
	if err := c.SetYouTubeTVSyncAccountEnabled(ctx, "user-000", false); err != nil {
		t.Fatal(err)
	}
	accounts, err := c.ListEnabledYouTubeTVSyncAccounts(ctx, 0)
	if err != nil || len(accounts) != 104 {
		t.Fatalf("disabled account retained: %d, %v", len(accounts), err)
	}
}

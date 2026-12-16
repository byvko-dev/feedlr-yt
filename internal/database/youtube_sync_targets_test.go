package database

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/aarondl/null/v9"
	"github.com/cufee/feedlr-yt/internal/database/models"
	"github.com/matryer/is"
)

func TestYouTubeSyncTargetsPersistenceAndDisconnect(t *testing.T) {
	c := newTestClient(t)
	ctx := context.Background()
	for _, id := range []string{"one", "two"} {
		if _, err := c.CreateUser(ctx, id, id); err != nil {
			t.Fatal(err)
		}
		if err := c.UpsertYouTubeSyncCredentials(ctx, id, []byte("encrypted"), "hash"); err != nil {
			t.Fatal(err)
		}
		account, err := c.GetYouTubeSyncAccountByUserID(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		state := &models.YoutubeSyncTarget{AccountID: account.ID, SourceID: "feed", PlaylistID: "remote-" + id, LastAttemptAt: time.Now().UTC().Truncate(time.Microsecond)}
		if err := c.UpsertYouTubeSyncTarget(ctx, state); err != nil {
			t.Fatal(err)
		}
		state.Title = "Updated"
		if err := c.UpsertYouTubeSyncTarget(ctx, state); err != nil {
			t.Fatal(err)
		}
		states, err := c.ListYouTubeSyncTargets(ctx, account.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(states) != 1 || states[0].PlaylistID != "remote-"+id || states[0].Title != "Updated" || !states[0].LastAttemptAt.Equal(state.LastAttemptAt) {
			t.Fatalf("unexpected stored states: %+v", states)
		}
		if id == "one" {
			if err := c.DeleteYouTubeSyncAccount(ctx, id); err != nil {
				t.Fatal(err)
			}
			states, err = c.ListYouTubeSyncTargets(ctx, account.ID)
			if err != nil || len(states) != 0 {
				t.Fatalf("disconnect retained export mappings: %v, %v", states, err)
			}
		}
	}
}

func TestYouTubeSyncCredentialsPreserveAccountAndProgress(t *testing.T) {
	is := is.New(t)
	c := newTestClient(t)
	ctx := t.Context()
	user, err := c.CreateUser(ctx, "viewer", "viewer")
	is.NoErr(err)
	is.True(errors.Is(c.SetYouTubeSyncAccountEnabled(ctx, user.ID, true), sql.ErrNoRows))
	is.NoErr(c.UpsertYouTubeSyncCredentials(ctx, user.ID, []byte("old"), "hash"))
	account, err := c.GetYouTubeSyncAccountByUserID(ctx, user.ID)
	is.NoErr(err)
	is.NoErr(c.SetYouTubeSyncAccountEnabled(ctx, user.ID, false))
	is.NoErr(c.UpdateYouTubeSyncPlaylistID(ctx, user.ID, "remote"))
	now := time.Now().UTC().Truncate(time.Microsecond)
	is.NoErr(c.UpdateYouTubeSyncRunResult(ctx, user.ID, YouTubeSyncRunResult{
		LastSyncAttemptAt: now, LastSyncedAt: null.TimeFrom(now.Add(-time.Hour)), LastError: "expired",
	}))

	is.NoErr(c.UpsertYouTubeSyncCredentials(ctx, user.ID, []byte("new"), "new-hash"))
	enabled, err := c.ListEnabledYouTubeSyncAccounts(ctx, 0)
	is.NoErr(err)
	is.True(len(enabled) == 1)
	updated := enabled[0]
	is.True(updated.ID == account.ID && updated.CreatedAt.Equal(account.CreatedAt))
	is.True(string(updated.RefreshTokenEnc) == "new" && updated.EncSecretHash == "new-hash")
	is.True(updated.SyncEnabled && updated.LastError == "")
	is.True(updated.PlaylistID.Valid && updated.PlaylistID.String == "remote")
	is.True(updated.LastSyncAttemptAt.Valid && updated.LastSyncAttemptAt.Time.Equal(now))
	is.True(updated.LastSyncedAt.Valid && updated.LastSyncedAt.Time.Equal(now.Add(-time.Hour)))
	is.True(!updated.LastFeedVideoPublishedAt.Valid)
}

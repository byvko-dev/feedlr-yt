package database

import (
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/aarondl/null/v9"
	"github.com/cufee/feedlr-yt/internal/database/models"
	"github.com/matryer/is"
)

func TestYouTubeSyncTargetsPersistenceAndDisconnect(t *testing.T) {
	is, ctx := is.New(t), t.Context()
	c := newTestClient(t)
	accounts := map[string]string{}
	stamp := time.Unix(1000, 0)
	for _, id := range []string{"one", "two"} {
		_, err := c.CreateUser(ctx, id, id)
		is.NoErr(err)
		is.NoErr(c.UpsertYouTubeSyncCredentials(ctx, id, []byte("encrypted"), "hash"))
		account, err := c.GetYouTubeSyncAccountByUserID(ctx, id)
		is.NoErr(err)
		accounts[id] = account.ID
		state := &models.YoutubeSyncTarget{AccountID: account.ID, SourceID: "feed", PlaylistID: "remote-" + id, LastAttemptAt: stamp}
		is.NoErr(c.UpsertYouTubeSyncTarget(ctx, state))
		state.Title = "Updated " + id
		is.NoErr(c.UpsertYouTubeSyncTarget(ctx, state))
	}
	states, err := c.ListYouTubeSyncTargets(ctx, accounts["one"])
	is.NoErr(err)
	is.True(len(states) == 1 && states[0].Title == "Updated one")
	is.NoErr(c.DeleteYouTubeSyncAccount(ctx, "one"))
	states, err = c.ListYouTubeSyncTargets(ctx, accounts["one"])
	is.NoErr(err)
	is.Equal(len(states), 0)
	states, err = c.ListYouTubeSyncTargets(ctx, accounts["two"])
	is.NoErr(err)
	is.Equal(len(states), 1)
	is.True(states[0].PlaylistID == "remote-two" && states[0].Title == "Updated two" && states[0].LastAttemptAt.Equal(stamp))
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
	is.NoErr(c.UpdateYouTubeSyncRefreshToken(ctx, user.ID, []byte("rotated"), "hash2"))
	rotated, err := c.GetYouTubeSyncAccountByUserID(ctx, user.ID)
	is.NoErr(err)
	is.True(!rotated.SyncEnabled && rotated.LastError == "expired" && string(rotated.RefreshTokenEnc) == "rotated")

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

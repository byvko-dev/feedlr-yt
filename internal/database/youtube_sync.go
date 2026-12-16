package database

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/aarondl/null/v9"
	"github.com/cufee/feedlr-yt/internal/database/models"
	"go.laravel.com/db"
)

type YouTubeSyncClient interface {
	ListYouTubeSyncTargets(ctx context.Context, accountID string) ([]*models.YoutubeSyncTarget, error)
	UpsertYouTubeSyncTarget(ctx context.Context, target *models.YoutubeSyncTarget) error
	GetYouTubeSyncAccountByUserID(ctx context.Context, userID string) (*models.YoutubeSyncAccount, error)
	UpsertYouTubeSyncCredentials(ctx context.Context, userID string, encryptedRefreshToken []byte, secretHash string) error
	UpdateYouTubeSyncRefreshToken(ctx context.Context, userID string, encryptedRefreshToken []byte, secretHash string) error
	SetYouTubeSyncAccountEnabled(ctx context.Context, userID string, enabled bool) error
	DeleteYouTubeSyncAccount(ctx context.Context, userID string) error
	ListEnabledYouTubeSyncAccounts(ctx context.Context, limit int) ([]*models.YoutubeSyncAccount, error)
	UpdateYouTubeSyncPlaylistID(ctx context.Context, userID, playlistID string) error
	UpdateYouTubeSyncRunResult(ctx context.Context, userID string, result YouTubeSyncRunResult) error
}

func (c *postgresClient) ListYouTubeSyncTargets(ctx context.Context, accountID string) ([]*models.YoutubeSyncTarget, error) {
	return pointers(db.Table("youtube_sync_targets").WhereEq("account_id", accountID).Get[models.YoutubeSyncTarget](c.context(ctx)))
}

func (c *postgresClient) UpsertYouTubeSyncTarget(ctx context.Context, target *models.YoutubeSyncTarget) error {
	if target == nil {
		return errors.New("no YouTube sync target provided for upsert")
	}
	_, err := db.Table("youtube_sync_targets").Upsert(c.context(ctx), []db.Values{{
		"account_id": target.AccountID, "source_id": target.SourceID, "playlist_id": target.PlaylistID,
		"title": target.Title, "description": target.Description, "last_attempt_at": target.LastAttemptAt,
	}}, []string{"account_id", "source_id"}, nil)
	return err
}

type YouTubeSyncRunResult struct {
	LastFeedVideoPublishedAt null.Time
	LastSyncedAt             null.Time
	LastSyncAttemptAt        time.Time
	LastError                string
}

func (c *postgresClient) GetYouTubeSyncAccountByUserID(ctx context.Context, userID string) (*models.YoutubeSyncAccount, error) {
	return oneRecord(db.Table("youtube_sync_accounts").WhereEq("user_id", userID).First[models.YoutubeSyncAccount](c.context(ctx)))
}

func (c *postgresClient) UpsertYouTubeSyncCredentials(ctx context.Context, userID string, encryptedRefreshToken []byte, secretHash string) error {
	now := time.Now().UTC()
	_, err := db.Table("youtube_sync_accounts").Upsert(c.context(ctx), []db.Values{{
		"id": ensureID(""), "user_id": userID, "created_at": now, "updated_at": now,
		"refresh_token_enc": encryptedRefreshToken, "enc_secret_hash": secretHash,
		"sync_enabled": true, "last_error": "",
	}}, []string{"user_id"}, []string{"refresh_token_enc", "enc_secret_hash", "sync_enabled", "last_error", "updated_at"})
	return err
}

func (c *postgresClient) updateYouTubeSyncAccount(ctx context.Context, userID string, values db.Values) error {
	updated, err := db.Table("youtube_sync_accounts").WhereEq("user_id", userID).Update(c.context(ctx), values)
	if err == nil && updated == 0 {
		return sql.ErrNoRows
	}
	return err
}

func (c *postgresClient) SetYouTubeSyncAccountEnabled(ctx context.Context, userID string, enabled bool) error {
	return c.updateYouTubeSyncAccount(ctx, userID, db.Values{"sync_enabled": enabled})
}

func (c *postgresClient) UpdateYouTubeSyncRefreshToken(ctx context.Context, userID string, encryptedRefreshToken []byte, secretHash string) error {
	return c.updateYouTubeSyncAccount(ctx, userID, db.Values{
		"refresh_token_enc": encryptedRefreshToken, "enc_secret_hash": secretHash, "updated_at": time.Now().UTC(),
	})
}

func (c *postgresClient) DeleteYouTubeSyncAccount(ctx context.Context, userID string) error {
	deleted, err := db.Table("youtube_sync_accounts").WhereEq("user_id", userID).Delete(c.context(ctx))
	if err == nil && deleted == 0 {
		return sql.ErrNoRows
	}
	return err
}

func (c *postgresClient) ListEnabledYouTubeSyncAccounts(ctx context.Context, limit int) ([]*models.YoutubeSyncAccount, error) {
	if limit <= 0 {
		limit = 100
	}

	return pointers(db.Table("youtube_sync_accounts").WhereEq("sync_enabled", true).
		OrderBy("last_synced_at").OrderBy("updated_at").Limit(limit).Get[models.YoutubeSyncAccount](c.context(ctx)))
}

func (c *postgresClient) UpdateYouTubeSyncPlaylistID(ctx context.Context, userID, playlistID string) error {
	return c.updateYouTubeSyncAccount(ctx, userID, db.Values{"playlist_id": playlistID})
}

func (c *postgresClient) UpdateYouTubeSyncRunResult(ctx context.Context, userID string, result YouTubeSyncRunResult) error {
	if result.LastSyncAttemptAt.IsZero() {
		return errors.New("last sync attempt timestamp is required")
	}

	return c.updateYouTubeSyncAccount(ctx, userID, db.Values{
		"last_feed_video_published_at": result.LastFeedVideoPublishedAt,
		"last_synced_at":               result.LastSyncedAt,
		"last_sync_attempt_at":         result.LastSyncAttemptAt.UTC(),
		"last_error":                   result.LastError,
	})
}

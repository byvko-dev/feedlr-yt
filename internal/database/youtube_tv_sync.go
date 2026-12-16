package database

import (
	"context"
	"database/sql"
	"time"

	"github.com/aarondl/null/v9"
	"go.laravel.com/db"
	"go.laravel.com/model"
)

const youTubeTVSyncStateDisconnected = "disconnected"

type YouTubeTVSyncAccount struct {
	ID               string
	CreatedAt        time.Time
	UpdatedAt        time.Time
	UserID           string
	ScreenID         string
	ScreenName       string
	LoungeTokenEnc   []byte
	EncSecretHash    string
	SyncEnabled      bool
	ConnectionState  string
	StateReason      string
	LastConnectedAt  null.Time
	LastEventAt      null.Time
	LastDisconnectAt null.Time
	LastUserActivity null.Time `db:"last_user_activity_at"`
	LastVideoID      null.String
	LastError        string
}

func (YouTubeTVSyncAccount) TableName() string { return "youtube_tv_sync_accounts" }

// null.Scan(nil) leaves Set false, but a loaded account represents explicit
// NULLs, not the omitted fields of a partial state update.
func (a *YouTubeTVSyncAccount) markLoaded() {
	a.LastConnectedAt.Set = true
	a.LastEventAt.Set = true
	a.LastDisconnectAt.Set = true
	a.LastUserActivity.Set = true
	a.LastVideoID.Set = true
}

type YouTubeTVSyncStateUpdate struct {
	ConnectionState  string
	StateReason      string
	LastError        string
	LastConnectedAt  null.Time
	LastEventAt      null.Time
	LastDisconnectAt null.Time
	LastUserActivity null.Time
	LastVideoID      null.String
}

type YouTubeTVSyncClient interface {
	GetYouTubeTVSyncAccountByUserID(ctx context.Context, userID string) (*YouTubeTVSyncAccount, error)
	UpsertYouTubeTVSyncCredentials(ctx context.Context, userID, screenID, screenName string, loungeTokenEnc []byte, secretHash string) error
	UpdateYouTubeTVSyncLoungeToken(ctx context.Context, userID, screenID, screenName string, loungeTokenEnc []byte, secretHash string) error
	SetYouTubeTVSyncAccountEnabled(ctx context.Context, userID string, enabled bool) error
	DeleteYouTubeTVSyncAccount(ctx context.Context, userID string) error
	// ListEnabledYouTubeTVSyncAccounts returns all enabled accounts when limit <= 0.
	ListEnabledYouTubeTVSyncAccounts(ctx context.Context, limit int) ([]*YouTubeTVSyncAccount, error)
	UpdateYouTubeTVSyncState(ctx context.Context, userID string, update YouTubeTVSyncStateUpdate) error
	GetUserLastSessionActivity(ctx context.Context, userID string) (null.Time, error)
}

func tvSyncAccount(userID string) *model.Builder[YouTubeTVSyncAccount] {
	return model.Query[YouTubeTVSyncAccount]().WhereEq("user_id", userID)
}

func (c *postgresClient) GetYouTubeTVSyncAccountByUserID(ctx context.Context, userID string) (*YouTubeTVSyncAccount, error) {
	account, err := tvSyncAccount(userID).First(c.context(ctx))
	account.markLoaded()
	return oneRecord(account, err)
}

// UpsertYouTubeTVSyncCredentials also drops any replica's lease, so a
// connection using the previous pairing stops at its next renewal.
func (c *postgresClient) UpsertYouTubeTVSyncCredentials(ctx context.Context, userID, screenID, screenName string, loungeTokenEnc []byte, secretHash string) error {
	now := time.Now().UTC()
	// On conflict PostgreSQL uses the incoming row's defaults for omitted
	// state and lease columns. Keep the original id, created_at and receiver_seen_at.
	_, err := db.Table(YouTubeTVSyncAccount{}.TableName()).Upsert(c.context(ctx), []db.Values{{
		"id": ensureID(""), "created_at": now, "updated_at": now, "user_id": userID,
		"screen_id": screenID, "screen_name": screenName, "lounge_token_enc": loungeTokenEnc, "enc_secret_hash": secretHash,
		"sync_enabled": true, "connection_state": youTubeTVSyncStateDisconnected,
	}}, []string{"user_id"}, []string{
		"updated_at", "screen_id", "screen_name", "lounge_token_enc", "enc_secret_hash",
		"sync_enabled", "connection_state", "state_reason", "last_connected_at", "last_event_at",
		"last_disconnect_at", "last_user_activity_at", "last_video_id", "last_error",
		"owner_id", "lease_until", "receiver_online",
	})
	return err
}

func tvSyncWriteResult(affected int64, err error) error {
	if err == nil && affected == 0 {
		return sql.ErrNoRows
	}
	return err
}

func (c *postgresClient) SetYouTubeTVSyncAccountEnabled(ctx context.Context, userID string, enabled bool) error {
	return tvSyncWriteResult(tvSyncAccount(userID).Update(c.context(ctx), db.Values{"sync_enabled": enabled}))
}

func (c *postgresClient) UpdateYouTubeTVSyncLoungeToken(ctx context.Context, userID, screenID, screenName string, loungeTokenEnc []byte, secretHash string) error {
	return tvSyncWriteResult(tvSyncAccount(userID).Update(c.context(ctx), db.Values{
		"screen_id": screenID, "screen_name": screenName, "lounge_token_enc": loungeTokenEnc, "enc_secret_hash": secretHash,
	}))
}

func (c *postgresClient) DeleteYouTubeTVSyncAccount(ctx context.Context, userID string) error {
	return tvSyncWriteResult(tvSyncAccount(userID).Delete(c.context(ctx)))
}

func (c *postgresClient) ListEnabledYouTubeTVSyncAccounts(ctx context.Context, limit int) ([]*YouTubeTVSyncAccount, error) {
	q := model.Query[YouTubeTVSyncAccount]().WhereEq("sync_enabled", true).OrderBy("updated_at")
	if limit > 0 {
		q = q.Limit(limit)
	}
	accounts, err := q.Get(c.context(ctx))
	for i := range accounts {
		accounts[i].markLoaded()
	}
	return pointers(accounts, err)
}

func (c *postgresClient) UpdateYouTubeTVSyncState(ctx context.Context, userID string, update YouTubeTVSyncStateUpdate) error {
	values := db.Values{
		"connection_state": update.ConnectionState, "state_reason": update.StateReason, "last_error": update.LastError,
	}
	if update.LastConnectedAt.Valid {
		values["last_connected_at"] = update.LastConnectedAt
	}
	if update.LastEventAt.Valid {
		values["last_event_at"] = update.LastEventAt
	}
	if update.LastDisconnectAt.Valid {
		values["last_disconnect_at"] = update.LastDisconnectAt
	}
	if update.LastUserActivity.Valid {
		values["last_user_activity_at"] = update.LastUserActivity
	}
	if update.LastVideoID.Valid {
		values["last_video_id"] = update.LastVideoID
	}
	return tvSyncWriteResult(tvSyncAccount(userID).Update(c.context(ctx), values))
}

func (c *postgresClient) GetUserLastSessionActivity(ctx context.Context, userID string) (null.Time, error) {
	lastUsed, err := oneRecord(db.Table("sessions").WhereEq("user_id", userID).WhereEq("deleted", false).
		WhereGt("expires_at", time.Now().UTC()).OrderByDesc("last_used").Value[time.Time](c.context(ctx), "last_used"))
	if err != nil {
		return null.Time{}, err
	}
	return null.TimeFrom(lastUsed.UTC()), nil
}

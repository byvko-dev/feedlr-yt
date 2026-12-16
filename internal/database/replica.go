package database

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"time"

	"github.com/lucsky/cuid"
	"go.laravel.com/db"
)

// ReplicaClient holds the state replicas share instead of keeping it in memory.
type ReplicaClient interface {
	ClaimBackgroundJobRun(ctx context.Context, name string, slot time.Time, owner string, lease time.Duration) (bool, error)
	RenewBackgroundJobRun(ctx context.Context, name string, slot time.Time, owner string, lease time.Duration) (bool, error)
	FinishBackgroundJobRun(ctx context.Context, name string, slot time.Time, owner string) error

	ClaimYouTubeTVSyncLease(ctx context.Context, userID, owner string, lease time.Duration) (bool, error)
	RenewYouTubeTVSyncLease(ctx context.Context, userID, owner string, lease time.Duration, receiverOnline bool) (bool, error)
	ReleaseYouTubeTVSyncLease(ctx context.Context, userID, owner string) error
	YouTubeTVReceiverOnline(ctx context.Context, userID string, freshness time.Duration) (bool, error)

	CreateYouTubeTVCommand(ctx context.Context, userID, videoID string, position float64) (string, error)
	ClaimYouTubeTVCommands(ctx context.Context, userIDs []string, maxAge time.Duration) ([]YouTubeTVCommand, error)
	FinishYouTubeTVCommand(ctx context.Context, id, status, failure string) error
	GetYouTubeTVCommand(ctx context.Context, id string) (status, failure string, err error)
	ExpireYouTubeTVCommand(ctx context.Context, id string) (bool, error)

	SavePlaybackSession(ctx context.Context, id, userID string, manifest, resources []byte, expiresAt time.Time) error
	GetPlaybackSession(ctx context.Context, id string) (userID string, manifest, resources []byte, expiresAt time.Time, err error)

	DeleteExpiredReplicaState(ctx context.Context) error

	// WithAdvisoryLock runs fn while holding a lock on key that every replica
	// respects. The lock ends with fn or with its database connection.
	WithAdvisoryLock(ctx context.Context, key string, fn func() error) error
}

// Values the database compares against TV sync state set by internal/logic.
const youTubeTVSyncStatePausedInactive = "paused_inactive_user"

const (
	YouTubeTVCommandPending = "pending"
	YouTubeTVCommandRunning = "running"
	YouTubeTVCommandDone    = "done"
	YouTubeTVCommandOffline = "offline"
	YouTubeTVCommandFailed  = "failed"
	YouTubeTVCommandExpired = "expired"
)

type YouTubeTVCommand struct {
	ID, UserID, VideoID string
	Position            float64
}

func rowsChanged(result sql.Result, err error) (bool, error) {
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n > 0, err
}

// ClaimBackgroundJobRun lets one replica run a scheduled job for slot. A slot
// already claimed, or a previous run still holding its lease, is skipped.
func (c *postgresClient) ClaimBackgroundJobRun(ctx context.Context, name string, slot time.Time, owner string, lease time.Duration) (bool, error) {
	return rowsChanged(db.Exec(c.context(ctx), `INSERT INTO background_job_runs (name, slot, owner, locked_until)
		VALUES (?, ?, ?, clock_timestamp() + make_interval(secs => ?))
		ON CONFLICT (name) DO UPDATE SET slot = excluded.slot, owner = excluded.owner, locked_until = excluded.locked_until
		WHERE background_job_runs.slot < excluded.slot AND background_job_runs.locked_until <= clock_timestamp()`,
		name, slot.UTC(), owner, lease.Seconds()))
}

func (c *postgresClient) RenewBackgroundJobRun(ctx context.Context, name string, slot time.Time, owner string, lease time.Duration) (bool, error) {
	return rowsChanged(db.Exec(c.context(ctx), `UPDATE background_job_runs SET locked_until = clock_timestamp() + make_interval(secs => ?)
		WHERE name = ? AND slot = ? AND owner = ?`, lease.Seconds(), name, slot.UTC(), owner))
}

func (c *postgresClient) FinishBackgroundJobRun(ctx context.Context, name string, slot time.Time, owner string) error {
	_, err := db.Table("background_job_runs").WhereEq("name", name).WhereEq("slot", slot.UTC()).WhereEq("owner", owner).
		Update(c.context(ctx), db.Values{"locked_until": db.Raw("clock_timestamp()")})
	return err
}

// ClaimYouTubeTVSyncLease gives owner the account's Lounge connection when no
// other replica holds a live lease. It also renews owner's own lease.
func (c *postgresClient) ClaimYouTubeTVSyncLease(ctx context.Context, userID, owner string, lease time.Duration) (bool, error) {
	return rowsChanged(db.Exec(c.context(ctx), `UPDATE youtube_tv_sync_accounts
		SET owner_id = ?, lease_until = clock_timestamp() + make_interval(secs => ?)
		WHERE user_id = ? AND sync_enabled AND connection_state <> ?
		AND (owner_id IS NULL OR owner_id = ? OR lease_until IS NULL OR lease_until <= clock_timestamp())`,
		owner, lease.Seconds(), userID, youTubeTVSyncStatePausedInactive, owner))
}

// RenewYouTubeTVSyncLease fails once the account is disabled, paused, deleted,
// or taken over, so the owner stops its connection.
func (c *postgresClient) RenewYouTubeTVSyncLease(ctx context.Context, userID, owner string, lease time.Duration, receiverOnline bool) (bool, error) {
	return rowsChanged(db.Exec(c.context(ctx), `UPDATE youtube_tv_sync_accounts
		SET lease_until = clock_timestamp() + make_interval(secs => ?), receiver_online = ?, receiver_seen_at = clock_timestamp()
		WHERE user_id = ? AND owner_id = ? AND sync_enabled AND connection_state <> ?`,
		lease.Seconds(), receiverOnline, userID, owner, youTubeTVSyncStatePausedInactive))
}

func (c *postgresClient) ReleaseYouTubeTVSyncLease(ctx context.Context, userID, owner string) error {
	_, err := db.Table("youtube_tv_sync_accounts").WhereEq("user_id", userID).WhereEq("owner_id", owner).
		Update(c.context(ctx), db.Values{"owner_id": nil, "lease_until": nil, "receiver_online": false})
	return err
}

// YouTubeTVReceiverOnline reports the presence last published by the replica
// holding the account's live lease.
func (c *postgresClient) YouTubeTVReceiverOnline(ctx context.Context, userID string, freshness time.Duration) (bool, error) {
	online, err := db.SelectOne[bool](c.context(ctx), `SELECT receiver_online AND lease_until > clock_timestamp()
		AND receiver_seen_at > clock_timestamp() - make_interval(secs => ?)
		FROM youtube_tv_sync_accounts WHERE user_id = ? AND sync_enabled AND owner_id IS NOT NULL`,
		freshness.Seconds(), userID)
	if db.IsNotFound(err) {
		return false, nil
	}
	return online, err
}

func (c *postgresClient) CreateYouTubeTVCommand(ctx context.Context, userID, videoID string, position float64) (string, error) {
	id := cuid.New()
	err := db.Table("youtube_tv_commands").Insert(c.context(ctx), db.Values{
		"id": id, "user_id": userID, "video_id": videoID, "position": position,
		"status": YouTubeTVCommandPending, "error": "", "created_at": db.Raw("clock_timestamp()"), "updated_at": db.Raw("clock_timestamp()"),
	})
	return id, err
}

// ClaimYouTubeTVCommands takes pending commands for accounts this replica
// owns. Commands older than maxAge have been abandoned by their requester.
func (c *postgresClient) ClaimYouTubeTVCommands(ctx context.Context, userIDs []string, maxAge time.Duration) ([]YouTubeTVCommand, error) {
	if len(userIDs) == 0 {
		return nil, nil
	}
	var commands []YouTubeTVCommand
	err := db.SelectInto(c.context(ctx), &commands, `UPDATE youtube_tv_commands SET status = ?, updated_at = clock_timestamp()
		WHERE id IN (SELECT id FROM youtube_tv_commands
		 WHERE status = ? AND user_id = ANY(?) AND created_at > clock_timestamp() - make_interval(secs => ?)
		 ORDER BY created_at FOR UPDATE SKIP LOCKED)
		AND status = ?
		RETURNING id, user_id, video_id, position`,
		YouTubeTVCommandRunning, YouTubeTVCommandPending, userIDs, maxAge.Seconds(), YouTubeTVCommandPending)
	if err != nil {
		return nil, err
	}
	return commands, nil
}

func (c *postgresClient) FinishYouTubeTVCommand(ctx context.Context, id, status, failure string) error {
	_, err := db.Table("youtube_tv_commands").WhereEq("id", id).WhereEq("status", YouTubeTVCommandRunning).
		Update(c.context(ctx), db.Values{"status": status, "error": failure, "updated_at": db.Raw("clock_timestamp()")})
	return err
}

func (c *postgresClient) GetYouTubeTVCommand(ctx context.Context, id string) (status, failure string, err error) {
	command, err := oneRecord(db.Table("youtube_tv_commands").Select("status", "error").
		Find[struct{ Status, Error string }](c.context(ctx), id))
	if err != nil {
		return "", "", err
	}
	return command.Status, command.Error, nil
}

// ExpireYouTubeTVCommand withdraws a command no replica has started.
func (c *postgresClient) ExpireYouTubeTVCommand(ctx context.Context, id string) (bool, error) {
	n, err := db.Table("youtube_tv_commands").WhereEq("id", id).WhereEq("status", YouTubeTVCommandPending).
		Update(c.context(ctx), db.Values{"status": YouTubeTVCommandExpired, "updated_at": db.Raw("clock_timestamp()")})
	return n > 0, err
}

func (c *postgresClient) SavePlaybackSession(ctx context.Context, id, userID string, manifest, resources []byte, expiresAt time.Time) error {
	return db.Table("playback_sessions").Insert(c.context(ctx), db.Values{
		"id": id, "user_id": userID, "manifest": manifest, "resources": resources,
		"expires_at": expiresAt.UTC(), "created_at": db.Raw("clock_timestamp()"),
	})
}

func (c *postgresClient) GetPlaybackSession(ctx context.Context, id string) (userID string, manifest, resources []byte, expiresAt time.Time, err error) {
	type session struct {
		UserID              string
		Manifest, Resources []byte
		ExpiresAt           time.Time
	}
	s, err := oneRecord(db.Table("playback_sessions").Select("user_id", "manifest", "resources", "expires_at").Find[session](c.context(ctx), id))
	if err != nil {
		return "", nil, nil, time.Time{}, err
	}
	return s.UserID, s.Manifest, s.Resources, s.ExpiresAt, nil
}

func (c *postgresClient) WithAdvisoryLock(ctx context.Context, key string, fn func() error) error {
	// Session advisory locks must be acquired and released on the same connection.
	conn, err := c.conn.Pool().Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `SELECT pg_advisory_lock(hashtextextended($1, 0))`, key); err != nil {
		// Cancellation may race with acquisition. Never pool a possible lock holder.
		_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		return err
	}
	defer func() {
		unlockCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var unlocked bool
		if err := conn.QueryRowContext(unlockCtx, `SELECT pg_advisory_unlock(hashtextextended($1, 0))`, key).Scan(&unlocked); err != nil || !unlocked {
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
	}()
	return fn()
}

// DeleteExpiredReplicaState removes expired playback sessions and finished or
// abandoned TV commands.
func (c *postgresClient) DeleteExpiredReplicaState(ctx context.Context) error {
	ctx = c.context(ctx)
	if _, err := db.Exec(ctx, `DELETE FROM playback_sessions WHERE expires_at < clock_timestamp()`); err != nil {
		return err
	}
	_, err := db.Exec(ctx, `DELETE FROM youtube_tv_commands WHERE created_at < clock_timestamp() - interval '1 hour'`)
	return err
}

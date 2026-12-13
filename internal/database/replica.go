package database

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"time"

	"github.com/lucsky/cuid"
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
	DeletePlaybackSession(ctx context.Context, id string) error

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
	return rowsChanged(c.db.ExecContext(ctx, `INSERT INTO background_job_runs (name, slot, owner, locked_until)
		VALUES ($1, $2, $3, clock_timestamp() + make_interval(secs => $4))
		ON CONFLICT (name) DO UPDATE SET slot = excluded.slot, owner = excluded.owner, locked_until = excluded.locked_until
		WHERE background_job_runs.slot < excluded.slot AND background_job_runs.locked_until <= clock_timestamp()`,
		name, slot.UTC(), owner, lease.Seconds()))
}

func (c *postgresClient) RenewBackgroundJobRun(ctx context.Context, name string, slot time.Time, owner string, lease time.Duration) (bool, error) {
	return rowsChanged(c.db.ExecContext(ctx, `UPDATE background_job_runs SET locked_until = clock_timestamp() + make_interval(secs => $4)
		WHERE name = $1 AND slot = $2 AND owner = $3`, name, slot.UTC(), owner, lease.Seconds()))
}

func (c *postgresClient) FinishBackgroundJobRun(ctx context.Context, name string, slot time.Time, owner string) error {
	_, err := c.db.ExecContext(ctx, `UPDATE background_job_runs SET locked_until = clock_timestamp()
		WHERE name = $1 AND slot = $2 AND owner = $3`, name, slot.UTC(), owner)
	return err
}

// ClaimYouTubeTVSyncLease gives owner the account's Lounge connection when no
// other replica holds a live lease. It also renews owner's own lease.
func (c *postgresClient) ClaimYouTubeTVSyncLease(ctx context.Context, userID, owner string, lease time.Duration) (bool, error) {
	return rowsChanged(c.db.ExecContext(ctx, `UPDATE youtube_tv_sync_accounts
		SET owner_id = $2, lease_until = clock_timestamp() + make_interval(secs => $3)
		WHERE user_id = $1 AND sync_enabled AND connection_state <> $4
		AND (owner_id IS NULL OR owner_id = $2 OR lease_until IS NULL OR lease_until <= clock_timestamp())`,
		userID, owner, lease.Seconds(), youTubeTVSyncStatePausedInactive))
}

// RenewYouTubeTVSyncLease fails once the account is disabled, paused, deleted,
// or taken over, so the owner stops its connection.
func (c *postgresClient) RenewYouTubeTVSyncLease(ctx context.Context, userID, owner string, lease time.Duration, receiverOnline bool) (bool, error) {
	return rowsChanged(c.db.ExecContext(ctx, `UPDATE youtube_tv_sync_accounts
		SET lease_until = clock_timestamp() + make_interval(secs => $3), receiver_online = $4, receiver_seen_at = clock_timestamp()
		WHERE user_id = $1 AND owner_id = $2 AND sync_enabled AND connection_state <> $5`,
		userID, owner, lease.Seconds(), receiverOnline, youTubeTVSyncStatePausedInactive))
}

func (c *postgresClient) ReleaseYouTubeTVSyncLease(ctx context.Context, userID, owner string) error {
	_, err := c.db.ExecContext(ctx, `UPDATE youtube_tv_sync_accounts
		SET owner_id = NULL, lease_until = NULL, receiver_online = false
		WHERE user_id = $1 AND owner_id = $2`, userID, owner)
	return err
}

// YouTubeTVReceiverOnline reports the presence last published by the replica
// holding the account's live lease.
func (c *postgresClient) YouTubeTVReceiverOnline(ctx context.Context, userID string, freshness time.Duration) (bool, error) {
	var online bool
	err := c.db.QueryRowContext(ctx, `SELECT receiver_online AND lease_until > clock_timestamp()
		AND receiver_seen_at > clock_timestamp() - make_interval(secs => $2)
		FROM youtube_tv_sync_accounts WHERE user_id = $1 AND sync_enabled AND owner_id IS NOT NULL`,
		userID, freshness.Seconds()).Scan(&online)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return online, err
}

func (c *postgresClient) CreateYouTubeTVCommand(ctx context.Context, userID, videoID string, position float64) (string, error) {
	id := cuid.New()
	_, err := c.db.ExecContext(ctx, `INSERT INTO youtube_tv_commands (id, user_id, video_id, position, status, error, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, '', clock_timestamp(), clock_timestamp())`, id, userID, videoID, position, YouTubeTVCommandPending)
	return id, err
}

// ClaimYouTubeTVCommands takes pending commands for accounts this replica
// owns. Commands older than maxAge have been abandoned by their requester.
func (c *postgresClient) ClaimYouTubeTVCommands(ctx context.Context, userIDs []string, maxAge time.Duration) ([]YouTubeTVCommand, error) {
	if len(userIDs) == 0 {
		return nil, nil
	}
	rows, err := c.db.QueryContext(ctx, `UPDATE youtube_tv_commands SET status = $3, updated_at = clock_timestamp()
		WHERE id IN (SELECT id FROM youtube_tv_commands
		 WHERE status = $4 AND user_id = ANY($1) AND created_at > clock_timestamp() - make_interval(secs => $2)
		 ORDER BY created_at FOR UPDATE SKIP LOCKED)
		AND status = $4
		RETURNING id, user_id, video_id, position`, userIDs, maxAge.Seconds(), YouTubeTVCommandRunning, YouTubeTVCommandPending)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var commands []YouTubeTVCommand
	for rows.Next() {
		var v YouTubeTVCommand
		if err := rows.Scan(&v.ID, &v.UserID, &v.VideoID, &v.Position); err != nil {
			return nil, err
		}
		commands = append(commands, v)
	}
	return commands, rows.Err()
}

func (c *postgresClient) FinishYouTubeTVCommand(ctx context.Context, id, status, failure string) error {
	_, err := c.db.ExecContext(ctx, `UPDATE youtube_tv_commands SET status = $2, error = $3, updated_at = clock_timestamp()
		WHERE id = $1 AND status = $4`, id, status, failure, YouTubeTVCommandRunning)
	return err
}

func (c *postgresClient) GetYouTubeTVCommand(ctx context.Context, id string) (status, failure string, err error) {
	err = c.db.QueryRowContext(ctx, `SELECT status, error FROM youtube_tv_commands WHERE id = $1`, id).Scan(&status, &failure)
	return
}

// ExpireYouTubeTVCommand withdraws a command no replica has started.
func (c *postgresClient) ExpireYouTubeTVCommand(ctx context.Context, id string) (bool, error) {
	return rowsChanged(c.db.ExecContext(ctx, `UPDATE youtube_tv_commands SET status = $2, updated_at = clock_timestamp()
		WHERE id = $1 AND status = $3`, id, YouTubeTVCommandExpired, YouTubeTVCommandPending))
}

func (c *postgresClient) SavePlaybackSession(ctx context.Context, id, userID string, manifest, resources []byte, expiresAt time.Time) error {
	_, err := c.db.ExecContext(ctx, `INSERT INTO playback_sessions (id, user_id, manifest, resources, expires_at, created_at)
		VALUES ($1, $2, $3, $4, $5, clock_timestamp())`, id, userID, manifest, resources, expiresAt.UTC())
	return err
}

func (c *postgresClient) GetPlaybackSession(ctx context.Context, id string) (userID string, manifest, resources []byte, expiresAt time.Time, err error) {
	err = c.db.QueryRowContext(ctx, `SELECT user_id, manifest, resources, expires_at FROM playback_sessions WHERE id = $1`, id).
		Scan(&userID, &manifest, &resources, &expiresAt)
	return
}

func (c *postgresClient) DeletePlaybackSession(ctx context.Context, id string) error {
	_, err := c.db.ExecContext(ctx, `DELETE FROM playback_sessions WHERE id = $1`, id)
	return err
}

func (c *postgresClient) WithAdvisoryLock(ctx context.Context, key string, fn func() error) error {
	conn, err := c.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `SELECT pg_advisory_lock(hashtextextended($1, 0))`, key); err != nil {
		return err
	}
	defer func() {
		unlockCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := conn.ExecContext(unlockCtx, `SELECT pg_advisory_unlock(hashtextextended($1, 0))`, key); err != nil {
			// Closing a connection that still holds the lock releases it.
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
	}()
	return fn()
}

// DeleteExpiredReplicaState removes expired playback sessions and finished or
// abandoned TV commands.
func (c *postgresClient) DeleteExpiredReplicaState(ctx context.Context) error {
	if _, err := c.db.ExecContext(ctx, `DELETE FROM playback_sessions WHERE expires_at < clock_timestamp()`); err != nil {
		return err
	}
	_, err := c.db.ExecContext(ctx, `DELETE FROM youtube_tv_commands WHERE created_at < clock_timestamp() - interval '1 hour'`)
	return err
}

package database

import (
	"context"
	"time"

	"go.laravel.com/db"
)

type TVProgressClient interface {
	ClaimPendingTVProgress(context.Context, int) ([]TVProgressKey, error)
	ApplyPendingTVProgress(context.Context, TVProgressKey) error
}

type TVProgressKey struct {
	UserID, VideoID string
}

// Reserve work across replicas for longer than the 90s import timeout. A crash
// leaves the observation intact. Repeated failures back off to once a day.
func (c *postgresClient) ClaimPendingTVProgress(ctx context.Context, limit int) ([]TVProgressKey, error) {
	var keys []TVProgressKey
	err := db.SelectInto(c.context(ctx), &keys, `UPDATE pending_tv_progress SET
		retry_at = now() + LEAST(interval '1 day', interval '2 minutes' * (1 << LEAST(attempts, 10))),
		attempts = attempts + 1
		WHERE (user_id, video_id) IN (SELECT user_id, video_id FROM pending_tv_progress
			WHERE retry_at <= now() ORDER BY retry_at LIMIT ? FOR UPDATE SKIP LOCKED)
		RETURNING user_id, video_id`, limit)
	return keys, err
}

type tvObservation struct {
	Progress   int
	ObservedAt time.Time
}

func takeTVProgress(ctx context.Context, conn *stateConn, userID, videoID string) (tvObservation, error) {
	return db.SelectOne[tvObservation](conn.Context(ctx), `DELETE FROM pending_tv_progress
		WHERE user_id = ? AND video_id = ? RETURNING progress, observed_at`, userID, videoID)
}

// Read the latest position under the same lock as live progress. Never replay
// a snapshot taken before the network request, or reorder history by import time.
func (c *postgresClient) ApplyPendingTVProgress(ctx context.Context, key TVProgressKey) error {
	return c.immediate(ctx, "user:"+key.UserID, func(conn *stateConn) error {
		pending, err := takeTVProgress(ctx, conn, key.UserID, key.VideoID)
		if IsErrNotFound(err) {
			return nil
		}
		if err != nil {
			return err
		}
		duration, err := db.Table("videos").On(conn).WhereEq("id", key.VideoID).Value[int](ctx, "duration")
		if err != nil {
			return err
		}
		// An existing view necessarily postdates a missing video (foreign key).
		inserted, err := rowsChanged(conn.Exec(ctx, `INSERT INTO views (id, user_id, video_id, progress, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT (user_id, video_id) DO NOTHING`,
			ensureID(""), key.UserID, key.VideoID, pending.Progress, pending.ObservedAt, pending.ObservedAt))
		if err != nil || !inserted {
			return err
		}
		return removeCompletedWatchLater(ctx, conn, key.UserID, key.VideoID, pending.Progress, duration)
	})
}

// Package migrations shares the Postgres scripts used by the Atlas init
// container and dbtest with Laravel's transactional migration runner.
package migrations

import (
	"context"
	_ "embed"
	"fmt"

	"go.laravel.com/db"
	"go.laravel.com/schema"
)

//go:embed 20261213000000_postgres_baseline.sql
var baselineSQL string

//go:embed 20261213000100_multi_replica.sql
var replicaSQL string

//go:embed 20261222000000_pending_tv_progress.sql
var pendingTVSQL string

// All runs in migration name order.
var All = []db.Migration{
	{Name: "20261213000000_postgres_baseline", Run: baseline},
	{Name: "20261213000100_multi_replica", Run: multiReplica},
	{Name: "20261222000000_pending_tv_progress", Run: func(ctx context.Context) error {
		return apply(ctx, pendingTVSQL, "pending_tv_progress")
	}},
}

func baseline(ctx context.Context) error {
	return apply(ctx, baselineSQL,
		"users", "sessions", "settings", "passkeys", "channels", "subscriptions", "videos", "views",
		"app_configuration", "playlists", "playlist_items", "youtube_sync_accounts", "youtube_sync_targets",
		"youtube_tv_sync_accounts", "podcast_shows", "podcast_feed_aliases", "podcast_episode_transcripts",
		"podcast_segment_analyses", "podcast_episode_segments", "podcast_transcript_contents",
		"podcast_processing_jobs", "podcast_transcription_slots", "podcast_source_validations")
}

func multiReplica(ctx context.Context) error {
	if err := apply(ctx, replicaSQL, "background_job_runs", "youtube_tv_commands", "playback_sessions"); err != nil {
		return err
	}
	ok, err := schema.HasColumns(ctx, "youtube_tv_sync_accounts", "owner_id", "lease_until", "receiver_online", "receiver_seen_at")
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("incomplete multi-replica schema: missing YouTube TV lease columns")
	}
	return nil
}

// Atlas applies these scripts atomically. Adopt each completed set of tables
// without replaying DDL or depending on where Atlas stores its revision log.
// A partial set is not safe to mark as migrated.
func apply(ctx context.Context, script string, tables ...string) error {
	n, err := db.Table("information_schema.tables").
		WhereRaw("table_schema = current_schema()").Where("table_type", "=", "BASE TABLE").
		WhereIn("table_name", tables).Count(ctx)
	if err != nil {
		return err
	}
	switch n {
	case 0:
		_, err := db.Unprepared(ctx, script)
		return err
	case len(tables):
		return nil
	default:
		return fmt.Errorf("incomplete schema: found %d of %d expected tables", n, len(tables))
	}
}

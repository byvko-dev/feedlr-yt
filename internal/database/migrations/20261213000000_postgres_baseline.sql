-- Postgres baseline equivalent to the final SQLite schema
-- (internal/database/sqlite/migrations through 20261022183000). Names of
-- tables, columns, constraints, and indexes are unchanged; SQLite date,
-- integer, and blob columns become timestamptz, bigint, and bytea.

CREATE TABLE "users" (
  "id" text NOT NULL,
  "created_at" timestamptz NOT NULL,
  "updated_at" timestamptz NOT NULL,
  "permissions" text NOT NULL DEFAULT '',
  "username" text NOT NULL,
  PRIMARY KEY ("id")
);
CREATE UNIQUE INDEX "idx_users_username" ON "users" ("username");

CREATE TABLE "sessions" (
  "id" text NOT NULL,
  "created_at" timestamptz NOT NULL,
  "updated_at" timestamptz NOT NULL,
  "user_id" text NULL,
  "connection_id" text NULL,
  "expires_at" timestamptz NOT NULL,
  "last_used" timestamptz NOT NULL,
  "deleted" boolean NOT NULL DEFAULT false,
  "meta" bytea NOT NULL DEFAULT ''::bytea,
  PRIMARY KEY ("id")
);
CREATE INDEX "idx_sessions_id_expires_at_deleted" ON "sessions" ("id", "expires_at", "deleted");
CREATE INDEX "idx_sessions_user_id_expires_at_deleted" ON "sessions" ("user_id", "expires_at", "deleted");
CREATE INDEX "idx_sessions_user_id_last_used_deleted" ON "sessions" ("user_id", "last_used", "deleted");

CREATE TABLE "settings" (
  "id" text NOT NULL,
  "created_at" timestamptz NOT NULL,
  "updated_at" timestamptz NOT NULL,
  "data" bytea NOT NULL,
  "user_id" text NOT NULL,
  PRIMARY KEY ("id"),
  CONSTRAINT "settings_user_id_fkey" FOREIGN KEY ("user_id") REFERENCES "users" ("id") ON DELETE CASCADE
);
CREATE INDEX "idx_settings_user_id" ON "settings" ("user_id");
CREATE UNIQUE INDEX "idx_settings_id_user_id_unique" ON "settings" ("id", "user_id");

CREATE TABLE "passkeys" (
  "id" text NOT NULL,
  "created_at" timestamptz NOT NULL,
  "updated_at" timestamptz NOT NULL,
  "label" text NOT NULL DEFAULT '',
  "data" bytea NOT NULL,
  "user_id" text NOT NULL,
  PRIMARY KEY ("id")
);
CREATE INDEX "idx_passkeys_user_id" ON "passkeys" ("user_id");

CREATE TABLE "channels" (
  "id" text NOT NULL,
  "created_at" timestamptz NOT NULL,
  "updated_at" timestamptz NOT NULL,
  "title" text NOT NULL,
  "description" text NOT NULL,
  "thumbnail" text NOT NULL DEFAULT '',
  "feed_updated_at" timestamptz NOT NULL DEFAULT '0001-01-01 00:00:00+00',
  "uploads_playlist_id" text NOT NULL DEFAULT '',
  PRIMARY KEY ("id")
);

CREATE TABLE "subscriptions" (
  "id" text NOT NULL,
  "created_at" timestamptz NOT NULL,
  "updated_at" timestamptz NOT NULL,
  "favorite" boolean NOT NULL,
  "channel_id" text NOT NULL,
  "user_id" text NOT NULL,
  "video_filter" text NOT NULL DEFAULT 'all',
  PRIMARY KEY ("id"),
  CONSTRAINT "subscriptions_channel_id_fkey" FOREIGN KEY ("channel_id") REFERENCES "channels" ("id") ON DELETE CASCADE,
  CONSTRAINT "subscriptions_user_id_fkey" FOREIGN KEY ("user_id") REFERENCES "users" ("id") ON DELETE CASCADE
);
CREATE INDEX "idx_subscriptions_user_id" ON "subscriptions" ("user_id");
CREATE INDEX "idx_subscriptions_user_id_favorite" ON "subscriptions" ("user_id", "favorite");
CREATE UNIQUE INDEX "idx_subscriptions_user_id_channel_id_unique" ON "subscriptions" ("user_id", "channel_id");
CREATE INDEX "idx_subscriptions_channel_id" ON "subscriptions" ("channel_id");

CREATE TABLE "videos" (
  "id" text NOT NULL,
  "created_at" timestamptz NOT NULL,
  "updated_at" timestamptz NOT NULL,
  "title" text NOT NULL,
  "description" text NOT NULL,
  "duration" bigint NOT NULL,
  "published_at" timestamptz NOT NULL,
  "private" boolean NOT NULL,
  "type" text NOT NULL,
  "media_url" text NULL,
  "channel_id" text NOT NULL,
  PRIMARY KEY ("id"),
  CONSTRAINT "videos_channel_id_fkey" FOREIGN KEY ("channel_id") REFERENCES "channels" ("id") ON DELETE CASCADE,
  CONSTRAINT "videos_media_url_by_type" CHECK ((type = 'podcast_episode' AND media_url IS NOT NULL AND media_url != '') OR (type != 'podcast_episode' AND media_url IS NULL))
);
CREATE INDEX "idx_videos_published_at" ON "videos" ("published_at");
CREATE INDEX "idx_videos_channel_id" ON "videos" ("channel_id");
CREATE INDEX "idx_videos_published_at_channel_id" ON "videos" ("published_at", "channel_id");

CREATE TABLE "views" (
  "id" text NOT NULL,
  "created_at" timestamptz NOT NULL,
  "updated_at" timestamptz NOT NULL,
  "user_id" text NOT NULL,
  "video_id" text NOT NULL,
  "progress" bigint NOT NULL,
  "hidden" boolean NULL DEFAULT false,
  PRIMARY KEY ("id"),
  CONSTRAINT "views_user_id_fkey" FOREIGN KEY ("user_id") REFERENCES "users" ("id") ON DELETE CASCADE,
  CONSTRAINT "views_video_id_fkey" FOREIGN KEY ("video_id") REFERENCES "videos" ("id")
);
CREATE INDEX "idx_views_user_id" ON "views" ("user_id");
CREATE INDEX "idx_views_user_id_hidden" ON "views" ("user_id", "hidden");
CREATE UNIQUE INDEX "idx_views_video_id_user_id" ON "views" ("video_id", "user_id");
CREATE INDEX "idx_views_video_id_user_id_hidden" ON "views" ("video_id", "user_id", "hidden");

CREATE TABLE "app_configuration" (
  "id" text NOT NULL,
  "created_at" timestamptz NOT NULL,
  "updated_at" timestamptz NOT NULL,
  "version" bigint NOT NULL,
  "data" bytea NOT NULL,
  PRIMARY KEY ("id")
);

CREATE TABLE "playlists" (
  "id" text NOT NULL,
  "created_at" timestamptz NOT NULL,
  "updated_at" timestamptz NOT NULL,
  "user_id" text NOT NULL,
  "slug" text NOT NULL,
  "name" text NOT NULL,
  "system" boolean NOT NULL DEFAULT false,
  "ttl_days" bigint NULL,
  "max_size" bigint NULL,
  "description" text NOT NULL DEFAULT '',
  "youtube_playlist_id" text NULL,
  PRIMARY KEY ("id"),
  CONSTRAINT "playlists_user_id_fkey" FOREIGN KEY ("user_id") REFERENCES "users" ("id") ON DELETE CASCADE
);
CREATE INDEX "idx_playlists_user_id" ON "playlists" ("user_id");
CREATE UNIQUE INDEX "idx_playlists_user_id_slug_unique" ON "playlists" ("user_id", "slug");
CREATE INDEX "idx_playlists_youtube_playlist_id" ON "playlists" ("youtube_playlist_id");

CREATE TABLE "playlist_items" (
  "id" text NOT NULL,
  "created_at" timestamptz NOT NULL,
  "updated_at" timestamptz NOT NULL,
  "playlist_id" text NOT NULL,
  "video_id" text NOT NULL,
  "position" bigint NOT NULL DEFAULT 0,
  PRIMARY KEY ("id"),
  CONSTRAINT "playlist_items_playlist_id_fkey" FOREIGN KEY ("playlist_id") REFERENCES "playlists" ("id") ON DELETE CASCADE,
  CONSTRAINT "playlist_items_video_id_fkey" FOREIGN KEY ("video_id") REFERENCES "videos" ("id")
);
CREATE INDEX "idx_playlist_items_playlist_id" ON "playlist_items" ("playlist_id");
CREATE UNIQUE INDEX "idx_playlist_items_playlist_id_video_id_unique" ON "playlist_items" ("playlist_id", "video_id");
CREATE INDEX "idx_playlist_items_playlist_id_created_at" ON "playlist_items" ("playlist_id", "created_at");
CREATE INDEX "idx_playlist_items_playlist_id_position" ON "playlist_items" ("playlist_id", "position");

CREATE TABLE "youtube_sync_accounts" (
  "id" text NOT NULL,
  "created_at" timestamptz NOT NULL,
  "updated_at" timestamptz NOT NULL,
  "user_id" text NOT NULL,
  "refresh_token_enc" bytea NOT NULL,
  "enc_secret_hash" text NOT NULL,
  "playlist_id" text NULL,
  "sync_enabled" boolean NOT NULL DEFAULT true,
  "last_feed_video_published_at" timestamptz NULL,
  "last_synced_at" timestamptz NULL,
  "last_sync_attempt_at" timestamptz NULL,
  "last_error" text NOT NULL DEFAULT '',
  PRIMARY KEY ("id"),
  CONSTRAINT "youtube_sync_accounts_user_id_fkey" FOREIGN KEY ("user_id") REFERENCES "users" ("id") ON DELETE CASCADE
);
CREATE UNIQUE INDEX "idx_youtube_sync_accounts_user_id_unique" ON "youtube_sync_accounts" ("user_id");
CREATE INDEX "idx_youtube_sync_accounts_sync_enabled_last_synced_at" ON "youtube_sync_accounts" ("sync_enabled", "last_synced_at");

CREATE TABLE "youtube_sync_targets" (
  "account_id" text NOT NULL,
  "source_id" text NOT NULL,
  "playlist_id" text NOT NULL DEFAULT '',
  "title" text NOT NULL DEFAULT '',
  "description" text NOT NULL DEFAULT '',
  "last_attempt_at" timestamptz NOT NULL,
  PRIMARY KEY ("account_id", "source_id"),
  CONSTRAINT "youtube_sync_targets_account_id_fkey" FOREIGN KEY ("account_id") REFERENCES "youtube_sync_accounts" ("id") ON DELETE CASCADE
);

CREATE TABLE "youtube_tv_sync_accounts" (
  "id" text NOT NULL,
  "created_at" timestamptz NOT NULL,
  "updated_at" timestamptz NOT NULL,
  "user_id" text NOT NULL,
  "screen_id" text NOT NULL,
  "screen_name" text NOT NULL DEFAULT '',
  "lounge_token_enc" bytea NOT NULL,
  "enc_secret_hash" text NOT NULL,
  "sync_enabled" boolean NOT NULL DEFAULT true,
  "connection_state" text NOT NULL DEFAULT 'disconnected',
  "state_reason" text NOT NULL DEFAULT '',
  "last_connected_at" timestamptz NULL,
  "last_event_at" timestamptz NULL,
  "last_disconnect_at" timestamptz NULL,
  "last_user_activity_at" timestamptz NULL,
  "last_video_id" text NULL,
  "last_error" text NOT NULL DEFAULT '',
  PRIMARY KEY ("id"),
  CONSTRAINT "youtube_tv_sync_accounts_user_id_fkey" FOREIGN KEY ("user_id") REFERENCES "users" ("id") ON DELETE CASCADE
);
CREATE UNIQUE INDEX "idx_youtube_tv_sync_accounts_user_id_unique" ON "youtube_tv_sync_accounts" ("user_id");
CREATE INDEX "idx_youtube_tv_sync_accounts_sync_enabled_connection_state" ON "youtube_tv_sync_accounts" ("sync_enabled", "connection_state");
CREATE INDEX "idx_youtube_tv_sync_accounts_last_event_at" ON "youtube_tv_sync_accounts" ("last_event_at");

CREATE TABLE "podcast_shows" (
  "channel_id" text NOT NULL,
  "created_at" timestamptz NOT NULL,
  "updated_at" timestamptz NOT NULL,
  "feed_url" text NOT NULL,
  "etag" text NULL,
  "last_modified" text NULL,
  PRIMARY KEY ("channel_id"),
  CONSTRAINT "podcast_shows_channel_id_fkey" FOREIGN KEY ("channel_id") REFERENCES "channels" ("id") ON DELETE CASCADE
);
CREATE UNIQUE INDEX "idx_podcast_shows_feed_url_unique" ON "podcast_shows" ("feed_url");

CREATE TABLE "podcast_feed_aliases" (
  "feed_url" text NOT NULL,
  "channel_id" text NOT NULL,
  PRIMARY KEY ("feed_url"),
  CONSTRAINT "podcast_feed_aliases_channel_id_fkey" FOREIGN KEY ("channel_id") REFERENCES "podcast_shows" ("channel_id") ON DELETE CASCADE
);
CREATE INDEX "idx_podcast_feed_aliases_channel_id" ON "podcast_feed_aliases" ("channel_id");

CREATE TABLE "podcast_episode_transcripts" (
  "video_id" text NOT NULL,
  "url" text NOT NULL,
  "mime_type" text NOT NULL,
  "language" text NULL,
  "rel" text NULL,
  "updated_at" timestamptz NOT NULL,
  PRIMARY KEY ("video_id"),
  CONSTRAINT "podcast_episode_transcripts_video_id_fkey" FOREIGN KEY ("video_id") REFERENCES "videos" ("id") ON DELETE CASCADE
);

CREATE TABLE "podcast_segment_analyses" (
  "id" text NOT NULL,
  "video_id" text NOT NULL,
  "transcript_hash" text NOT NULL,
  "transcript_url" text NOT NULL,
  "model" text NOT NULL,
  "prompt_version" text NOT NULL,
  "status" text NOT NULL,
  "error" text NULL,
  "started_at" timestamptz NULL,
  "completed_at" timestamptz NULL,
  "created_at" timestamptz NOT NULL,
  "updated_at" timestamptz NOT NULL,
  "input_json" bytea NOT NULL DEFAULT '{}'::bytea,
  PRIMARY KEY ("id"),
  CONSTRAINT "podcast_segment_analyses_video_id_fkey" FOREIGN KEY ("video_id") REFERENCES "videos" ("id") ON DELETE CASCADE
);
CREATE UNIQUE INDEX "idx_podcast_segment_analyses_input_unique" ON "podcast_segment_analyses" ("video_id", "transcript_hash", "model", "prompt_version");

CREATE TABLE "podcast_episode_segments" (
  "id" text NOT NULL,
  "video_id" text NOT NULL,
  "analysis_id" text NULL,
  "source" text NOT NULL,
  "position" bigint NOT NULL,
  "category" text NOT NULL,
  "start_ms" bigint NOT NULL,
  "end_ms" bigint NOT NULL,
  "start_cue" bigint NOT NULL,
  "end_cue" bigint NOT NULL,
  "start_text" text NOT NULL,
  "end_text" text NOT NULL,
  "reason" text NOT NULL,
  "brand" text NULL,
  PRIMARY KEY ("id"),
  CONSTRAINT "podcast_episode_segments_video_id_fkey" FOREIGN KEY ("video_id") REFERENCES "videos" ("id") ON DELETE CASCADE,
  CONSTRAINT "podcast_episode_segments_analysis_id_fkey" FOREIGN KEY ("analysis_id") REFERENCES "podcast_segment_analyses" ("id") ON DELETE CASCADE
);
CREATE UNIQUE INDEX "idx_podcast_episode_segments_analysis_position" ON "podcast_episode_segments" ("analysis_id", "position");

CREATE TABLE "podcast_transcript_contents" (
  "video_id" text NOT NULL,
  "source_key" text NOT NULL,
  "source" text NOT NULL,
  "source_url" text NOT NULL,
  "content_hash" text NOT NULL,
  "model" text NOT NULL,
  "duration_ms" bigint NOT NULL,
  "cues_json" bytea NOT NULL,
  "usage_json" bytea NOT NULL,
  "updated_at_ms" bigint NOT NULL,
  "input_json" bytea NOT NULL DEFAULT '{}'::bytea,
  PRIMARY KEY ("video_id", "source_key"),
  CONSTRAINT "podcast_transcript_contents_video_id_fkey" FOREIGN KEY ("video_id") REFERENCES "videos" ("id") ON DELETE CASCADE
);

CREATE TABLE "podcast_processing_jobs" (
  "id" text NOT NULL,
  "video_id" text NOT NULL,
  "source_key" text NOT NULL,
  "model" text NOT NULL,
  "prompt_version" text NOT NULL,
  "status" text NOT NULL,
  "phase" text NOT NULL,
  "error" text NOT NULL,
  "transcript_hash" text NOT NULL,
  "analysis_id" text NOT NULL,
  "duration_ms" bigint NOT NULL,
  "token" text NOT NULL,
  "lease_until_ms" bigint NOT NULL,
  "created_at_ms" bigint NOT NULL,
  "updated_at_ms" bigint NOT NULL,
  PRIMARY KEY ("id"),
  CONSTRAINT "podcast_processing_jobs_video_id_fkey" FOREIGN KEY ("video_id") REFERENCES "videos" ("id") ON DELETE CASCADE
);
CREATE UNIQUE INDEX "idx_podcast_processing_jobs_input_unique" ON "podcast_processing_jobs" ("video_id", "source_key", "model", "prompt_version");
CREATE INDEX "idx_podcast_processing_jobs_status_lease" ON "podcast_processing_jobs" ("status", "lease_until_ms");

CREATE TABLE "podcast_transcription_slots" (
  "token" text NOT NULL,
  "lease_until_ms" bigint NOT NULL,
  PRIMARY KEY ("token")
);

CREATE TABLE "podcast_source_validations" (
  "video_id" text NOT NULL,
  "metadata_key" text NOT NULL,
  "fingerprint" text NOT NULL,
  "input_json" bytea NOT NULL,
  "validated_at" timestamptz NOT NULL,
  PRIMARY KEY ("video_id", "metadata_key"),
  CONSTRAINT "podcast_source_validations_video_id_fkey" FOREIGN KEY ("video_id") REFERENCES "videos" ("id") ON DELETE CASCADE
);

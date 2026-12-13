-- State that lets several replicas share work that a single process used to
-- keep in memory.

-- One run per scheduled slot across replicas; locked_until fences a run that
-- is still in progress and expires if its replica dies.
CREATE TABLE "background_job_runs" (
  "name" text NOT NULL,
  "slot" timestamptz NOT NULL,
  "owner" text NOT NULL,
  "locked_until" timestamptz NOT NULL,
  PRIMARY KEY ("name")
);

-- The replica holding a TV account's lease runs its Lounge connection and
-- publishes whether the receiver is online for the other replicas.
ALTER TABLE "youtube_tv_sync_accounts"
  ADD COLUMN "owner_id" text NULL,
  ADD COLUMN "lease_until" timestamptz NULL,
  ADD COLUMN "receiver_online" boolean NOT NULL DEFAULT false,
  ADD COLUMN "receiver_seen_at" timestamptz NULL;

-- "Send to TV" requests that arrive at a replica without the connection.
CREATE TABLE "youtube_tv_commands" (
  "id" text NOT NULL,
  "user_id" text NOT NULL,
  "video_id" text NOT NULL,
  "position" double precision NOT NULL,
  "status" text NOT NULL DEFAULT 'pending',
  "error" text NOT NULL DEFAULT '',
  "created_at" timestamptz NOT NULL,
  "updated_at" timestamptz NOT NULL,
  PRIMARY KEY ("id"),
  CONSTRAINT "youtube_tv_commands_user_id_fkey" FOREIGN KEY ("user_id") REFERENCES "users" ("id") ON DELETE CASCADE
);
CREATE INDEX "idx_youtube_tv_commands_status_user_id" ON "youtube_tv_commands" ("status", "user_id");

-- Native playback sessions, so manifest and media requests can reach any replica.
CREATE TABLE "playback_sessions" (
  "id" text NOT NULL,
  "user_id" text NOT NULL,
  "manifest" bytea NOT NULL,
  "resources" bytea NOT NULL,
  "expires_at" timestamptz NOT NULL,
  "created_at" timestamptz NOT NULL,
  PRIMARY KEY ("id")
);
CREATE INDEX "idx_playback_sessions_expires_at" ON "playback_sessions" ("expires_at");

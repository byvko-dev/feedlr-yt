-- A paired receiver can report progress before we have a videos row.
CREATE TABLE pending_tv_progress (
  user_id text NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  video_id text NOT NULL,
  progress bigint NOT NULL CHECK (progress > 0),
  observed_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  retry_at timestamptz NOT NULL DEFAULT now(),
  attempts integer NOT NULL DEFAULT 0,
  PRIMARY KEY (user_id, video_id)
);
CREATE INDEX pending_tv_progress_due ON pending_tv_progress (retry_at);

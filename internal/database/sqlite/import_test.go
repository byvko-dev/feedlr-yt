package sqlite

import (
	"bytes"
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/cufee/feedlr-yt/internal/database"
	"github.com/cufee/feedlr-yt/internal/database/dbtest"
)

// sqliteFixture builds a database the way production did: the SQLite
// migrations in order, an Atlas revision row, and rows written both by
// go-sqlite3 (time.Time parameters) and by SQL defaults such as datetime('now').
func sqliteFixture(t *testing.T, version string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "prod")
	db, err := sql.Open("sqlite3", "file:"+path+"?_fk=1")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	files, _ := filepath.Glob("migrations/*.sql")
	sort.Strings(files)
	for _, f := range files {
		script, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(string(script)); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(query, args...); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	exec(`CREATE TABLE atlas_schema_revisions (version text NOT NULL PRIMARY KEY, description text NOT NULL, error text NULL)`)
	exec(`INSERT INTO atlas_schema_revisions (version, description) VALUES ('20240807155610', 'init'), (?, 'latest')`, version)

	chicago := time.FixedZone("CDT", -5*60*60)
	created := time.Date(2026, 3, 4, 5, 6, 7, 891234567, chicago) // nanoseconds and an offset
	expires := time.Date(2026, 12, 31, 23, 59, 59, 0, time.UTC)
	blob := []byte{0x00, 0xff, 0x10, '{', '}'}

	exec(`INSERT INTO users (id, created_at, updated_at, permissions, username) VALUES ('u1', ?, ?, 'admin', 'Ana'), ('u2', ?, ?, '', 'bö')`, created, created, created, created)
	exec(`INSERT INTO sessions (id, created_at, updated_at, user_id, connection_id, expires_at, last_used, meta) VALUES ('s1', ?, ?, 'u1', NULL, ?, ?, ?)`, created, created, expires, created, []byte(`{"type":"user"}`))
	exec(`INSERT INTO sessions (id, created_at, updated_at, expires_at, last_used, deleted) VALUES ('s2', datetime('now'), datetime('now'), ?, datetime('now'), 1)`, expires)
	exec(`INSERT INTO settings (id, created_at, updated_at, data, user_id) VALUES ('st1', ?, ?, ?, 'u1')`, created, created, []byte(`{"PlayerVolume":40}`))
	exec(`INSERT INTO passkeys (id, created_at, updated_at, label, data, user_id) VALUES ('pk1', ?, ?, 'phone', ?, 'u1')`, created, created, blob)
	// feed_updated_at keeps its SQLite default '0'.
	exec(`INSERT INTO channels (id, created_at, updated_at, title, description) VALUES ('c1', ?, ?, 'Channel ☕', 'desc')`, created, created)
	exec(`INSERT INTO channels (id, created_at, updated_at, title, description, thumbnail, feed_updated_at, uploads_playlist_id) VALUES ('c2', ?, ?, 'Pod', 'd', 't', ?, 'UU2')`, created, created, created)
	exec(`INSERT INTO subscriptions (id, created_at, updated_at, favorite, channel_id, user_id) VALUES ('sub1', ?, ?, 1, 'c1', 'u1')`, created, created)
	exec(`INSERT INTO videos (id, created_at, updated_at, title, description, duration, published_at, private, type, media_url, channel_id) VALUES ('v1', ?, ?, 'T', 'D', 9876543210, ?, 0, 'video', NULL, 'c1')`, created, created, created)
	exec(`INSERT INTO videos (id, created_at, updated_at, title, description, duration, published_at, private, type, media_url, channel_id) VALUES ('ep1', ?, ?, 'E', 'D', 3600, ?, 0, 'podcast_episode', 'https://a.test/e.mp3', 'c2')`, created, created, created)
	exec(`INSERT INTO views (id, created_at, updated_at, user_id, video_id, progress) VALUES ('vw1', ?, ?, 'u1', 'v1', 42)`, created, created)
	exec(`INSERT INTO views (id, created_at, updated_at, user_id, video_id, progress, hidden) VALUES ('vw2', ?, ?, 'u1', 'ep1', 0, NULL)`, created, created)
	exec(`INSERT INTO app_configuration (id, created_at, updated_at, version, data) VALUES ('youtube-auth', ?, ?, 3, ?)`, created, created, blob)
	exec(`INSERT INTO playlists (id, created_at, updated_at, user_id, slug, name, system, ttl_days, max_size) VALUES ('p1', ?, ?, 'u1', 'watch-later', 'Watch Later', 1, 30, NULL)`, created, created)
	exec(`INSERT INTO playlist_items (id, created_at, updated_at, playlist_id, video_id, position) VALUES ('pi1', datetime('now'), datetime('now'), 'p1', 'v1', 0)`)
	exec(`INSERT INTO youtube_sync_accounts (id, created_at, updated_at, user_id, refresh_token_enc, enc_secret_hash, last_synced_at) VALUES ('ya1', ?, ?, 'u1', ?, 'hash', NULL)`, created, created, blob)
	exec(`INSERT INTO youtube_sync_targets (account_id, source_id, last_attempt_at) VALUES ('ya1', 'src', ?)`, created)
	exec(`INSERT INTO youtube_tv_sync_accounts (id, created_at, updated_at, user_id, screen_id, lounge_token_enc, enc_secret_hash, last_event_at) VALUES ('tv1', ?, ?, 'u1', 'screen', ?, 'hash', ?)`, created, created, blob, created)
	exec(`INSERT INTO podcast_shows (channel_id, created_at, updated_at, feed_url, etag) VALUES ('c2', ?, ?, 'https://a.test/feed', '"e"')`, created, created)
	exec(`INSERT INTO podcast_feed_aliases (feed_url, channel_id) VALUES ('https://old.test/feed', 'c2')`)
	exec(`INSERT INTO podcast_episode_transcripts (video_id, url, mime_type, updated_at) VALUES ('ep1', 'https://a.test/t.vtt', 'text/vtt', ?)`, created)
	exec(`INSERT INTO podcast_segment_analyses (id, video_id, transcript_hash, transcript_url, model, prompt_version, status, started_at, created_at, updated_at) VALUES ('an1', 'ep1', 'h', 'u', 'm', 'p', 'ready', ?, ?, ?)`, created, created, created)
	exec(`INSERT INTO podcast_episode_segments (id, video_id, analysis_id, source, position, category, start_ms, end_ms, start_cue, end_cue, start_text, end_text, reason) VALUES ('seg1', 'ep1', 'an1', 'llm', 0, 'sponsor', 1000, 2000, 1, 2, 'a', 'b', 'r')`)
	exec(`INSERT INTO podcast_transcript_contents (video_id, source_key, source, source_url, content_hash, model, duration_ms, cues_json, usage_json, updated_at_ms) VALUES ('ep1', 'k', 's', 'u', 'h', 'm', 1, ?, ?, 1760000000000)`, []byte(`[]`), []byte(`{}`))
	exec(`INSERT INTO podcast_processing_jobs (id, video_id, source_key, model, prompt_version, status, phase, error, transcript_hash, analysis_id, duration_ms, token, lease_until_ms, created_at_ms, updated_at_ms) VALUES ('j1', 'ep1', 'k', 'm', 'p', 'ready', 'ready', '', 'h', 'an1', 1, '', 0, 1, 2)`)
	exec(`INSERT INTO podcast_transcription_slots (token, lease_until_ms) VALUES ('slot', 5)`)
	exec(`INSERT INTO podcast_source_validations (video_id, metadata_key, fingerprint, input_json, validated_at) VALUES ('ep1', 'mk', 'fp', ?, ?)`, []byte(`{}`), created)
	return path
}

func TestImportCopiesEveryTableAndReadsBackThroughTheApplication(t *testing.T) {
	ctx := context.Background()
	source := sqliteFixture(t, FinalVersion)
	url := dbtest.URL(t)

	reports, err := Import(ctx, source, url)
	if err != nil {
		t.Fatal(err)
	}
	if len(reports) != len(Tables) {
		t.Fatalf("reported %d tables, want %d", len(reports), len(Tables))
	}
	for _, r := range reports {
		if r.Rows == 0 {
			t.Errorf("%s copied no rows; the fixture should cover every table", r.Table)
		}
	}

	db, err := database.NewPostgresClient(url)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	user, err := db.GetUser(ctx, "u1")
	if err != nil {
		t.Fatal(err)
	}
	wantCreated := time.Date(2026, 3, 4, 10, 6, 7, 891235000, time.UTC) // UTC, rounded to microseconds
	if !user.CreatedAt.Equal(wantCreated) || user.Permissions != "admin" {
		t.Fatalf("user = %+v, want created %v", user, wantCreated)
	}
	never, err := db.GetChannel(ctx, "c1")
	if err != nil || !never.FeedUpdatedAt.IsZero() {
		t.Fatalf("feed_updated_at default '0' should read as zero time: %v %v", never.FeedUpdatedAt, err)
	}
	videos, err := db.FindVideos(ctx, database.Video.ID("v1"))
	if err != nil || len(videos) != 1 || videos[0].Duration != 9876543210 || videos[0].Private {
		t.Fatalf("video = %+v, %v", videos, err)
	}
	views, err := db.GetUserViews(ctx, "u1")
	if err != nil || len(views) != 2 {
		t.Fatalf("views = %+v, %v", views, err)
	}
	for _, v := range views {
		if v.ID == "vw1" && (!v.Hidden.Valid || v.Hidden.Bool) {
			t.Fatalf("default hidden=false lost: %+v", v.Hidden)
		}
		if v.ID == "vw2" && v.Hidden.Valid {
			t.Fatalf("NULL hidden became %+v", v.Hidden)
		}
	}
	config, err := db.GetConfiguration(ctx, "youtube-auth")
	if err != nil || !bytes.Equal(config.Data, []byte{0x00, 0xff, 0x10, '{', '}'}) || config.Version != 3 {
		t.Fatalf("binary data = %+v, %v", config, err)
	}
	session, err := db.GetSession(ctx, "s1")
	if err != nil || !bytes.Equal(session.Meta, []byte(`{"type":"user"}`)) || session.ExpiresAt.Year() != 2026 {
		t.Fatalf("session = %+v, %v", session, err)
	}
	if _, err := db.GetSession(ctx, "s2"); !database.IsErrNotFound(err) {
		t.Fatalf("deleted session readable: %v", err)
	}
	items, err := db.GetPlaylistItems(ctx, "p1")
	if err != nil || len(items) != 1 || time.Since(items[0].CreatedAt) > time.Hour {
		t.Fatalf("datetime('now') playlist items = %+v, %v", items, err)
	}
	// New columns take their defaults.
	account, err := db.GetYouTubeTVSyncAccountByUserID(ctx, "u1")
	if err != nil || !account.SyncEnabled || account.ConnectionState != "disconnected" || !account.LastEventAt.Valid {
		t.Fatalf("tv account = %+v, %v", account, err)
	}

	// A second run must not merge into existing data.
	if _, err := Import(ctx, source, url); err == nil || !strings.Contains(err.Error(), "empty database") {
		t.Fatalf("second import: %v", err)
	}
}

func TestImportRefusesOtherSchemaVersionsAndBadValuesWithoutWriting(t *testing.T) {
	ctx := context.Background()
	url := dbtest.URL(t)
	if _, err := Import(ctx, sqliteFixture(t, "20261010172904"), url); err == nil || !strings.Contains(err.Error(), FinalVersion) {
		t.Fatalf("old schema version accepted: %v", err)
	}

	bad := sqliteFixture(t, FinalVersion)
	raw, err := sql.Open("sqlite3", "file:"+bad)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`UPDATE videos SET published_at = 'next tuesday' WHERE id = 'ep1'`); err != nil {
		t.Fatal(err)
	}
	raw.Close()
	if _, err := Import(ctx, bad, url); err == nil || !strings.Contains(err.Error(), "unparseable timestamp") {
		t.Fatalf("bad timestamp accepted: %v", err)
	}
	db, err := database.NewPostgresClient(url)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.GetUser(ctx, "u1"); !database.IsErrNotFound(err) {
		t.Fatalf("failed import left rows behind: %v", err)
	}
}

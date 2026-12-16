package database

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/aarondl/null/v9"
	"github.com/cufee/feedlr-yt/internal/database/models"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/matryer/is"
)

func TestPlaylistsCRUD(t *testing.T) {
	is := is.New(t)

	c := newTestClient(t)
	ctx := context.Background()

	// Create a test user first
	user, err := c.CreateUser(ctx, "test-user-playlists", "test-user-playlists")
	is.NoErr(err)

	// Create a test channel
	channel := &models.Channel{
		ID:          "test-channel-playlists",
		Title:       "Test Channel",
		Description: "Test Description",
	}
	is.NoErr(c.UpsertChannel(ctx, channel))

	// Create a test video
	video := &models.Video{
		ID:          "test-video-playlists",
		Title:       "Test Video",
		Description: "Test Description",
		Duration:    100,
		ChannelID:   channel.ID,
		Type:        "video",
		PublishedAt: time.Now(),
	}
	is.NoErr(c.UpsertVideos(ctx, video))

	// Test: Create a playlist
	playlist := NewWatchLaterPlaylist(user.ID)
	err = c.CreatePlaylist(ctx, playlist)
	is.NoErr(err)
	is.True(playlist.ID != "" && !playlist.CreatedAt.IsZero() && !playlist.UpdatedAt.IsZero())

	// Test: Get playlist by slug
	retrieved, err := c.GetPlaylistBySlug(ctx, user.ID, "watch-later")
	is.NoErr(err)
	is.True(retrieved.ID == playlist.ID)
	is.True(retrieved.Name == "Watch Later")
	is.True(retrieved.System == true)
	is.True(retrieved.TTLDays.Valid && retrieved.TTLDays.Int64 == 30)

	// Renaming a playlist must not overwrite its system or expiration settings.
	is.NoErr(c.UpdatePlaylist(ctx, &models.Playlist{ID: playlist.ID, Name: "Later"}))
	retrieved, err = c.GetPlaylistBySlug(ctx, user.ID, playlist.Slug)
	is.NoErr(err)
	is.True(retrieved.Name == "Later" && retrieved.Slug == playlist.Slug)
	is.True(retrieved.System && retrieved.TTLDays == playlist.TTLDays)

	ids, err := c.GetPlaylistVideoIDs(ctx, playlist.ID)
	is.NoErr(err)
	is.Equal(len(ids), 0)

	affected, err := c.SetWatchLaterMembership(ctx, user.ID, video.ID, true)
	is.NoErr(err)
	is.Equal(affected, []string{video.ID})

	// Item pages load both levels of the video relationship.
	items, err := c.GetPlaylistItems(ctx, playlist.ID)
	is.NoErr(err)
	is.True(len(items) == 1)
	is.True(items[0].VideoID == video.ID)
	is.True(items[0].Video != nil && items[0].Video.Title == "Test Video")
	is.True(items[0].Video.Channel != nil && items[0].Video.Channel.ID == channel.ID)

	items, err = c.GetWatchLaterItems(ctx, playlist.ID, 1, 0)
	is.NoErr(err)
	is.True(len(items) == 1 && items[0].Video != nil)
	is.True(items[0].Video.Channel != nil && items[0].Video.Channel.ID == channel.ID)

	deleted, err := c.CleanupExpiredPlaylistItems(ctx)
	is.NoErr(err)
	is.True(deleted == 0)

	affected, err = c.SetWatchLaterMembership(ctx, user.ID, video.ID, false)
	is.NoErr(err)
	is.Equal(affected, []string{video.ID})
	ids, err = c.GetPlaylistVideoIDs(ctx, playlist.ID)
	is.NoErr(err)
	is.Equal(len(ids), 0)

	is.NoErr(c.DeletePlaylist(ctx, playlist.ID))
	is.True(errors.Is(c.DeletePlaylist(ctx, playlist.ID), sql.ErrNoRows))
}

func TestPlaylistCleanupAppliesEachPlaylistsTTL(t *testing.T) {
	is := is.New(t)
	c := podcastProcessingFixture(t, 1)[0]
	ctx := t.Context()
	_, err := c.CreateUser(ctx, "viewer", "viewer")
	is.NoErr(err)
	for _, playlist := range []*models.Playlist{
		{ID: "short", UserID: "viewer", Slug: "short", TTLDays: null.Int64From(1)},
		{ID: "long", UserID: "viewer", Slug: "long", TTLDays: null.Int64From(30)},
		{ID: "keep", UserID: "viewer", Slug: "keep"},
	} {
		is.NoErr(c.CreatePlaylist(ctx, playlist))
		_, err := c.SetPlaylistMembership(ctx, playlist.UserID, playlist.ID, "episode-0", true)
		is.NoErr(err)
	}
	_, err = c.conn.Exec(ctx, `UPDATE playlist_items SET created_at = now() - interval '2 days'`)
	is.NoErr(err)
	deleted, err := c.CleanupExpiredPlaylistItems(ctx)
	is.NoErr(err)
	is.Equal(deleted, int64(1))
	remaining, err := c.GetVideoPlaylistIDs(ctx, "viewer", "episode-0")
	is.NoErr(err)
	is.Equal(remaining, []string{"keep", "long"})
}

func TestPlaylistAppendRollsBackTrimOnFailure(t *testing.T) {
	is := is.New(t)
	c := podcastProcessingFixture(t, 3)[0]
	ctx := t.Context()
	user, err := c.CreateUser(ctx, "viewer", "viewer")
	is.NoErr(err)
	playlist := &models.Playlist{UserID: user.ID, Slug: "queue", Name: "Queue", MaxSize: null.Int64From(2)}
	is.NoErr(c.CreatePlaylist(ctx, playlist))
	_, err = c.SetPlaylistMembership(ctx, user.ID, playlist.ID, "episode-0", true)
	is.NoErr(err)
	_, err = c.conn.Exec(ctx, `UPDATE playlist_items SET position = 5, created_at = now() - interval '1 day' WHERE playlist_id = ?`, playlist.ID)
	is.NoErr(err)
	_, err = c.SetPlaylistMembership(ctx, user.ID, playlist.ID, "episode-1", true)
	is.NoErr(err)

	// Repeating the oldest item at capacity must not evict or reposition it.
	affected, err := c.SetPlaylistMembership(ctx, user.ID, playlist.ID, "episode-0", true)
	is.NoErr(err)
	is.Equal(affected, []string{"episode-0"})

	// Missing videos fail before trimming, so reject an existing video at INSERT.
	_, err = c.conn.Exec(ctx, `ALTER TABLE playlist_items ADD CONSTRAINT reject_episode CHECK (video_id <> 'episode-2')`)
	is.NoErr(err)
	_, err = c.SetPlaylistMembership(ctx, user.ID, playlist.ID, "episode-2", true)
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); !ok || pgErr.ConstraintName != "reject_episode" {
		t.Fatalf("expected insert to violate reject_episode, got %v", err)
	}
	items, err := c.GetPlaylistItems(ctx, playlist.ID)
	is.NoErr(err)
	is.True(len(items) == 2)
	is.True(items[0].VideoID == "episode-0" && items[0].Position == 5)
	is.True(items[1].VideoID == "episode-1" && items[1].Position == 6)

	_, err = c.conn.Exec(ctx, `ALTER TABLE playlist_items DROP CONSTRAINT reject_episode`)
	is.NoErr(err)
	affected, err = c.SetPlaylistMembership(ctx, user.ID, playlist.ID, "episode-2", true)
	is.NoErr(err)
	is.Equal(affected, []string{"episode-2", "episode-0"})
	items, err = c.GetPlaylistItems(ctx, playlist.ID)
	is.NoErr(err)
	is.True(len(items) == 2)
	is.True(items[0].VideoID == "episode-1" && items[0].Position == 6)
	is.True(items[1].VideoID == "episode-2" && items[1].Position == 7)
}

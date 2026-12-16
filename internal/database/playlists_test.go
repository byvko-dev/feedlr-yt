package database

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/aarondl/null/v9"
	"github.com/cufee/feedlr-yt/internal/database/models"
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
	retrieved, err = c.GetPlaylistByID(ctx, playlist.ID)
	is.NoErr(err)
	is.True(retrieved.Name == "Later" && retrieved.Slug == playlist.Slug)
	is.True(retrieved.System && retrieved.TTLDays == playlist.TTLDays)

	// Test: Video is not in playlist initially
	inPlaylist, err := c.IsVideoInPlaylist(ctx, playlist.ID, video.ID)
	is.NoErr(err)
	is.True(!inPlaylist)

	// Test: Add video to playlist
	err = c.AddPlaylistItem(ctx, playlist.ID, video.ID)
	is.NoErr(err)

	// Test: Video is now in playlist
	inPlaylist, err = c.IsVideoInPlaylist(ctx, playlist.ID, video.ID)
	is.NoErr(err)
	is.True(inPlaylist)

	// Test: Get playlist items
	items, err := c.GetPlaylistItems(ctx, playlist.ID)
	is.NoErr(err)
	is.True(len(items) == 1)
	is.True(items[0].VideoID == video.ID)

	// Test: Get playlist items with video loaded
	items, err = c.GetPlaylistItems(ctx, playlist.ID, PlaylistItem.WithVideo())
	is.NoErr(err)
	is.True(len(items) == 1)
	is.True(items[0].R != nil)
	is.True(items[0].R.Video != nil)
	is.True(items[0].R.Video.Title == "Test Video")
	items, err = c.GetPlaylistItems(ctx, playlist.ID, PlaylistItem.WithVideo(), PlaylistItem.WithChannel())
	is.NoErr(err)
	is.True(len(items) == 1 && items[0].R != nil && items[0].R.Video != nil)
	is.True(items[0].R.Video.R != nil && items[0].R.Video.R.Channel != nil)
	is.True(items[0].R.Video.R.Channel.ID == channel.ID)

	deleted, err := c.CleanupExpiredPlaylistItems(ctx)
	is.NoErr(err)
	is.True(deleted == 0)

	// Test: Remove video from playlist
	err = c.RemovePlaylistItem(ctx, playlist.ID, video.ID)
	is.NoErr(err)

	// Test: Video is no longer in playlist
	inPlaylist, err = c.IsVideoInPlaylist(ctx, playlist.ID, video.ID)
	is.NoErr(err)
	is.True(!inPlaylist)

	is.NoErr(c.DeletePlaylist(ctx, playlist.ID))
	is.True(errors.Is(c.DeletePlaylist(ctx, playlist.ID), sql.ErrNoRows))
}

func TestPlaylistAppendRollsBackTrimOnFailure(t *testing.T) {
	is := is.New(t)
	c := podcastProcessingFixture(t, 3)[0]
	ctx := t.Context()
	user, err := c.CreateUser(ctx, "viewer", "viewer")
	is.NoErr(err)
	playlist := &models.Playlist{UserID: user.ID, Slug: "queue", Name: "Queue", MaxSize: null.Int64From(2)}
	is.NoErr(c.CreatePlaylist(ctx, playlist))
	first, err := c.GetPlaylistFirstVideoID(ctx, playlist.ID)
	is.NoErr(err)
	is.True(first == "")
	is.NoErr(c.AddPlaylistItemAtPosition(ctx, playlist.ID, "episode-0", 5))
	is.NoErr(c.AddPlaylistItemAtPosition(ctx, playlist.ID, "episode-0", 7))
	_, err = c.db.ExecContext(ctx, `UPDATE playlist_items SET created_at = now() - interval '1 day' WHERE playlist_id = $1`, playlist.ID)
	is.NoErr(err)
	is.NoErr(c.AddPlaylistItem(ctx, playlist.ID, "episode-1"))

	// A missing video fails the foreign key check after the oldest item is trimmed.
	is.True(c.AddPlaylistItem(ctx, playlist.ID, "missing") != nil)
	items, err := c.GetPlaylistItems(ctx, playlist.ID, PlaylistItem.OrderByPosition())
	is.NoErr(err)
	is.True(len(items) == 2)
	is.True(items[0].VideoID == "episode-0" && items[0].Position == 5)
	is.True(items[1].VideoID == "episode-1" && items[1].Position == 6)

	is.NoErr(c.AddPlaylistItem(ctx, playlist.ID, "episode-2"))
	_, err = c.GetPlaylistItemByVideoID(ctx, playlist.ID, "episode-0")
	is.True(errors.Is(err, sql.ErrNoRows))
	position, err := c.GetMaxPlaylistItemPosition(ctx, playlist.ID)
	is.NoErr(err)
	is.True(position == 7)
}

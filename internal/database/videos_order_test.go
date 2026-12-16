package database

import (
	"testing"
	"time"

	"github.com/aarondl/null/v9"
	"github.com/cufee/feedlr-yt/internal/database/models"
	"github.com/matryer/is"
)

func TestGetChannelVideosOrdersByPublishedAtFirst(t *testing.T) {
	is := is.New(t)
	client := setupVideoOrderFixture(t)

	videos, err := client.GetChannelVideos(t.Context(), []string{"channel-1"}, "all", 4)
	is.NoErr(err)
	is.Equal(len(videos), 4)

	// Expected: published_at DESC, created_at DESC, id DESC.
	is.Equal(videos[0].ID, "video-c")
	is.Equal(videos[1].ID, "video-b")
	is.Equal(videos[2].ID, "video-a")
	is.Equal(videos[3].ID, "video-z-old-backfill")
}

func TestGetChannelVideosFiltersBeforeGlobalLimit(t *testing.T) {
	is := is.New(t)
	client := setupVideoOrderFixture(t)
	ctx := t.Context()
	is.NoErr(client.UpsertChannel(ctx, &models.Channel{ID: "channel-2", Title: "Channel 2"}))
	stamp := time.Date(2026, 1, 16, 0, 0, 0, 0, time.UTC)
	is.NoErr(client.UpsertVideos(ctx,
		&models.Video{ID: "stream", Type: "live_stream", ChannelID: "channel-2", PublishedAt: stamp},
		&models.Video{ID: "private", Type: "private", ChannelID: "channel-1", PublishedAt: stamp.Add(time.Hour)},
		&models.Video{ID: "short", Type: "short", ChannelID: "channel-2", PublishedAt: stamp.Add(time.Hour)},
	))

	ids := []string{"channel-1", "channel-2"}
	videos, err := client.GetChannelVideos(ctx, ids, "all", 2)
	is.NoErr(err)
	is.Equal(len(videos), 2)
	is.Equal(videos[0].ID, "stream")
	is.Equal(videos[0].Channel.Title, "Channel 2")
	is.Equal(videos[1].ID, "video-c")
	is.Equal(videos[1].Channel.Title, "Channel 1")

	videos, err = client.GetChannelVideos(ctx, ids, "videos", 1)
	is.NoErr(err)
	is.Equal(len(videos), 1)
	is.Equal(videos[0].ID, "video-c")
	videos, err = client.GetChannelVideos(ctx, ids, "streams", 2)
	is.NoErr(err)
	is.Equal(len(videos), 1)
	is.Equal(videos[0].ID, "stream")
}

func TestGetCachedVideoIDsLeavesFailedVideosForRetry(t *testing.T) {
	is := is.New(t)
	client := setupVideoOrderFixture(t)
	ctx := t.Context()
	is.NoErr(client.UpsertVideos(ctx, &models.Video{ID: "failure", ChannelID: "channel-1", Type: "failed", PublishedAt: time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)}))
	ids, err := client.GetCachedVideoIDs(ctx, "channel-1", 2)
	is.NoErr(err)
	is.Equal(ids, []string{"video-c", "video-b"})
}

func TestVideoAndViewUpsertsKeepOriginalIdentityAndCreationTime(t *testing.T) {
	is := is.New(t)
	c := setupVideoOrderFixture(t)
	ctx := t.Context()
	original, err := c.GetVideoByID(ctx, "video-a")
	is.NoErr(err)
	refresh := &models.Video{ID: original.ID, ChannelID: original.ChannelID, Type: "video", Title: "refreshed", PublishedAt: original.PublishedAt}
	is.NoErr(c.UpsertVideos(ctx, refresh))
	is.True(refresh.CreatedAt.Equal(original.CreatedAt))
	video, err := c.GetVideoByID(ctx, original.ID, "channel")
	is.NoErr(err)
	is.Equal(video.Title, "refreshed")
	is.Equal(video.Channel.ID, original.ChannelID)
	is.True(video.CreatedAt.Equal(original.CreatedAt))

	_, err = c.CreateUser(ctx, "viewer", "viewer")
	is.NoErr(err)
	first := &models.View{UserID: "viewer", VideoID: original.ID, Hidden: null.BoolFrom(true)}
	is.NoErr(c.UpsertView(ctx, first))
	update := &models.View{UserID: "viewer", VideoID: original.ID, Progress: 42}
	is.NoErr(c.UpsertView(ctx, update))
	is.Equal(update.ID, first.ID)
	is.True(update.CreatedAt.Equal(first.CreatedAt))
	views, err := c.GetUserViews(ctx, "viewer", original.ID)
	is.NoErr(err)
	is.Equal(len(views), 1)
	is.Equal(views[0].Progress, update.Progress)
	is.Equal(views[0].Hidden, null.BoolFrom(false))
}

func setupVideoOrderFixture(t *testing.T) *postgresClient {
	t.Helper()
	is := is.New(t)

	client := newTestClient(t)
	ctx := t.Context()

	now := time.Date(2026, 2, 8, 12, 0, 0, 0, time.UTC)
	_, err := client.conn.Exec(ctx,
		`INSERT INTO channels (id, created_at, updated_at, title, description, thumbnail, feed_updated_at, uploads_playlist_id) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		"channel-1",
		now,
		now,
		"Channel 1",
		"desc",
		"thumb.png",
		now,
		"upl-1",
	)
	is.NoErr(err)

	type videoRow struct {
		id          string
		createdAt   time.Time
		publishedAt time.Time
	}
	rows := []videoRow{
		{
			id:          "video-a",
			createdAt:   time.Date(2026, 1, 15, 8, 0, 0, 0, time.UTC),
			publishedAt: time.Date(2026, 1, 15, 8, 0, 0, 0, time.UTC),
		},
		{
			id:          "video-z-old-backfill",
			createdAt:   time.Date(2026, 1, 16, 8, 0, 0, 0, time.UTC),
			publishedAt: time.Date(2024, 2, 1, 8, 0, 0, 0, time.UTC),
		},
		{
			id:          "video-b",
			createdAt:   time.Date(2026, 1, 15, 9, 0, 0, 0, time.UTC),
			publishedAt: time.Date(2026, 1, 15, 8, 0, 0, 0, time.UTC),
		},
		{
			id:          "video-c",
			createdAt:   time.Date(2026, 1, 15, 9, 0, 0, 0, time.UTC),
			publishedAt: time.Date(2026, 1, 15, 8, 0, 0, 0, time.UTC),
		},
	}

	for _, v := range rows {
		_, err = client.conn.Exec(ctx,
			`INSERT INTO videos (id, created_at, updated_at, title, description, duration, published_at, private, type, channel_id) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			v.id,
			v.createdAt,
			now,
			"title",
			"desc",
			100,
			v.publishedAt,
			false,
			"video",
			"channel-1",
		)
		is.NoErr(err)
	}

	return client
}

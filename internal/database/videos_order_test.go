package database

import (
	"testing"
	"time"

	"github.com/aarondl/null/v9"
	"github.com/cufee/feedlr-yt/internal/database/models"
	"github.com/matryer/is"
)

func TestGetChannelVideosFiltersBeforeGlobalLimit(t *testing.T) {
	is, ctx := is.New(t), t.Context()
	c := newTestClient(t)
	channels := []string{"one", "two"}
	for _, id := range channels {
		is.NoErr(c.UpsertChannel(ctx, &models.Channel{ID: id, Title: "Channel " + id}))
	}
	// Publication wins over backfill time; creation then ID break ties in that order.
	stamp := time.Unix(1000, 0)
	later := stamp.Add(time.Hour)
	is.NoErr(c.UpsertVideos(ctx,
		&models.Video{ID: "y", ChannelID: "one", Type: "video", PublishedAt: stamp, CreatedAt: stamp},
		&models.Video{ID: "z", ChannelID: "one", Type: "video", PublishedAt: stamp.Add(-time.Hour), CreatedAt: later},
		&models.Video{ID: "b", ChannelID: "one", Type: "video", PublishedAt: stamp, CreatedAt: later},
		&models.Video{ID: "c", ChannelID: "one", Type: "video", PublishedAt: stamp, CreatedAt: later},
		&models.Video{ID: "stream", ChannelID: "two", Type: "live_stream", PublishedAt: later},
		&models.Video{ID: "private", ChannelID: "one", Type: "private", PublishedAt: later.Add(time.Hour)},
		&models.Video{ID: "short", ChannelID: "two", Type: "short", PublishedAt: later.Add(time.Hour)},
	))
	for _, tc := range []struct {
		filter string
		limit  int
		want   []string
	}{
		{"all", 2, []string{"stream", "c"}},
		{"videos", 4, []string{"c", "b", "y", "z"}},
		{"streams", 2, []string{"stream"}},
	} {
		videos, err := c.GetChannelVideos(ctx, channels, tc.filter, tc.limit)
		is.NoErr(err)
		var ids []string
		for _, v := range videos {
			is.Equal(v.Channel.Title, "Channel "+v.ChannelID)
			ids = append(ids, v.ID)
		}
		is.Equal(ids, tc.want)
	}
	// Failed lookups must not crowd retryable uploads out of the cache window.
	is.NoErr(c.UpsertVideos(ctx, &models.Video{ID: "failure", ChannelID: "one", Type: "failed", PublishedAt: later.Add(2 * time.Hour)}))
	ids, err := c.GetCachedVideoIDs(ctx, "one", 2)
	is.NoErr(err)
	is.Equal(ids, []string{"private", "c"})
	// TV history can arrive before the watch page provides a date.
	is.NoErr(c.UpsertVideos(ctx,
		&models.Video{ID: "undated", ChannelID: "two", Type: "stream_recording", Duration: 3600},
		&models.Video{ID: "undated-private", ChannelID: "two", Type: "private"},
		&models.Video{ID: "undated-private", ChannelID: "two", Type: "failed", PublishedAt: later},
		&models.Video{ID: "undated-short", ChannelID: "two", Type: "short"},
	))
	ids, err = c.GetCachedVideoIDs(ctx, "two", 50)
	is.NoErr(err)
	is.Equal(ids, []string{"short", "stream", "undated-short"})
	degraded := &models.Video{ID: "undated-short", ChannelID: "two", Type: "video"}
	is.NoErr(c.UpsertVideos(ctx, degraded))
	is.Equal(degraded.Type, "short")
	refresh := &models.Video{ID: "undated", ChannelID: "two", Type: "stream_recording", PublishedAt: later}
	is.NoErr(c.UpsertVideos(ctx, refresh))
	is.Equal(refresh.Duration, int64(3600))
	is.NoErr(c.UpsertVideos(ctx, &models.Video{ID: "undated", ChannelID: "two", Type: "stream_recording"}))
	stored, err := c.GetVideoByID(ctx, "undated")
	is.NoErr(err)
	is.True(stored.PublishedAt.Equal(later))
	is.Equal(stored.Duration, int64(3600))
}

func TestVideoAndViewUpsertsKeepOriginalIdentityAndCreationTime(t *testing.T) {
	is, ctx := is.New(t), t.Context()
	c := newTestClient(t)
	is.NoErr(c.UpsertChannel(ctx, &models.Channel{ID: "channel"}))
	created := time.Unix(1000, 0)
	is.NoErr(c.UpsertVideos(ctx, &models.Video{ID: "video", ChannelID: "channel", Type: "video", CreatedAt: created}))
	refresh := &models.Video{ID: "video", ChannelID: "channel", Type: "video", Title: "refreshed"}
	is.NoErr(c.UpsertVideos(ctx, refresh))
	is.True(refresh.CreatedAt.Equal(created))
	previous, err := c.GetVideoByID(ctx, "video")
	is.NoErr(err)
	// A second importer has the playlist timestamp but the player refused its lookup.
	published := created.Add(-time.Minute)
	is.NoErr(c.UpsertVideos(ctx,
		&models.Video{ID: "video", ChannelID: "channel", Type: "failed", Title: "restricted", PublishedAt: published},
		&models.Video{ID: "video", ChannelID: "channel", Type: "failed", PublishedAt: created},
	))
	video, err := c.GetVideoByID(ctx, "video", "channel")
	is.NoErr(err)
	is.True(video.PublishedAt.Equal(published))
	is.True(video.UpdatedAt.Equal(previous.UpdatedAt))
	is.Equal(video.Type, "video")
	is.Equal(video.Title, "refreshed")
	is.Equal(video.Channel.ID, "channel")
	is.True(video.CreatedAt.Equal(created))

	_, err = c.CreateUser(ctx, "viewer", "viewer")
	is.NoErr(err)
	first := &models.View{UserID: "viewer", VideoID: video.ID, Hidden: null.BoolFrom(true), CreatedAt: created}
	is.NoErr(c.UpsertView(ctx, first))
	update := &models.View{UserID: "viewer", VideoID: video.ID, Progress: 42}
	is.NoErr(c.UpsertView(ctx, update))
	is.Equal(update.ID, first.ID)
	is.True(update.CreatedAt.Equal(created))
	views, err := c.GetUserViews(ctx, "viewer", video.ID)
	is.NoErr(err)
	is.Equal(len(views), 1)
	is.Equal(views[0].Progress, update.Progress)
	is.Equal(views[0].Hidden, null.BoolFrom(false))
}

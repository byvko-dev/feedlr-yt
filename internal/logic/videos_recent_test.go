package logic

import (
	"context"
	"testing"

	"github.com/aarondl/null/v9"
	"github.com/cufee/feedlr-yt/internal/database"
	"github.com/cufee/feedlr-yt/internal/database/dbtest"
	"github.com/cufee/feedlr-yt/internal/database/models"
	"github.com/cufee/feedlr-yt/internal/types"
	"github.com/matryer/is"
	"go.laravel.com/db"
	"go.laravel.com/db/postgres"
)

func TestGetRecentVideosPropsBatchesHistoryAndPagesWithinSource(t *testing.T) {
	is := is.New(t)
	ctx := t.Context()
	queries := 0
	conn, err := db.Open(db.Config{
		URL:      dbtest.URL(t),
		Listener: func(context.Context, db.ExecutedQuery) { queries++ },
	}, postgres.Driver)
	is.NoErr(err)
	t.Cleanup(func() { conn.Close() })
	store := database.New(conn)
	library := Library{DB: store}
	_, err = store.CreateUser(ctx, "viewer", "viewer")
	is.NoErr(err)
	is.NoErr(store.UpsertChannel(ctx, &models.Channel{ID: "show", Thumbnail: "art.jpg"}))
	is.NoErr(store.UpsertChannel(ctx, &models.Channel{ID: "creator", Title: "Creator"}))
	for i, video := range []*models.Video{
		{ID: "first", Type: "video", ChannelID: "creator"},
		{ID: "older", Type: "podcast_episode", ChannelID: "show", MediaURL: null.StringFrom("https://example.test/old")},
		{ID: "second", Type: "stream_recording", ChannelID: "creator"},
		{ID: "newer", Type: "podcast_episode", ChannelID: "show", MediaURL: null.StringFrom("https://example.test/new")},
	} {
		is.NoErr(store.UpsertVideos(ctx, video))
		is.NoErr(store.UpsertView(ctx, &models.View{UserID: "viewer", VideoID: video.ID, Progress: int64(i + 1), Hidden: null.BoolFrom(i == 2)}))
	}

	queries = 0
	feed, more, err := library.GetRecentVideosProps(ctx, "other", types.MediaSourceAll, 2, 0)
	is.NoErr(err)
	is.Equal(len(feed), 0)
	is.True(!more)
	is.Equal(queries, 1) // No video lookup for a viewer with no history.

	queries = 0
	feed, more, err = library.GetRecentVideosProps(ctx, "viewer", types.MediaSourceAll, 2, 0)
	is.NoErr(err)
	is.Equal(queries, 3) // Views, videos, channels regardless of page size.
	is.Equal(len(feed), 2)
	is.True(more)
	is.Equal(feed[0].ID, "newer")
	is.Equal(feed[0].Thumbnail, "art.jpg")
	is.Equal(feed[1].ID, "second")
	is.Equal(feed[1].Channel.Title, "Creator")
	is.Equal(feed[1].Progress, 3)
	is.True(feed[1].Hidden)

	feed, more, err = library.GetRecentVideosProps(ctx, "viewer", types.MediaSourceYouTube, 1, 0)
	is.NoErr(err)
	is.Equal(len(feed), 1)
	is.Equal(feed[0].ID, "second")
	is.True(more)

	feed, more, err = library.GetRecentVideosProps(ctx, "viewer", types.MediaSourcePodcasts, 1, 1)
	is.NoErr(err)
	is.Equal(len(feed), 1)
	is.Equal(feed[0].ID, "older")
	is.True(!more)
}

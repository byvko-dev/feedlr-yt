package logic

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cufee/feedlr-yt/internal/api/rss"
	"github.com/cufee/feedlr-yt/internal/api/youtube"
	"github.com/cufee/feedlr-yt/internal/api/youtube/core"
	"github.com/cufee/feedlr-yt/internal/database"
	"github.com/cufee/feedlr-yt/internal/database/models"
	"github.com/cufee/feedlr-yt/tests/mock"
	"github.com/matryer/is"
)

type interruptedPodcastRefresh struct{ database.Client }

func (interruptedPodcastRefresh) UpsertPodcastTranscript(context.Context, database.PodcastTranscript) error {
	return context.Canceled
}

func TestPodcastInterruptedRefreshRetriesBeforePublishingValidators(t *testing.T) {
	l := podcastLogicFixture(t)
	ctx := t.Context()
	db := l.DB
	if _, err := db.CreateUser(ctx, "listener", "listener"); err != nil {
		t.Fatal(err)
	}
	var version atomic.Int32
	version.Store(1)
	feed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		v := version.Load()
		etag := fmt.Sprintf(`"v%d"`, v)
		modified := time.Unix(int64(v), 0).UTC().Format(http.TimeFormat)
		if r.Header.Get("If-None-Match") == etag || r.Header.Get("If-Modified-Since") == modified {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", etag)
		w.Header().Set("Last-Modified", modified)
		fmt.Fprintf(w, `<rss version="2.0" xmlns:podcast="https://podcastindex.org/namespace/1.0"><channel>
			<title>Show</title><item><guid>one</guid><pubDate>Tue, 18 Aug 2026 15:00:00 +0000</pubDate>
			<enclosure url="https://example.test/one.mp3" type="audio/mpeg"/>
			<podcast:transcript url="https://example.test/v%d.vtt" type="text/vtt"/>
			</item></channel></rss>`, v)
	}))
	defer feed.Close()
	id := rss.ShowID(feed.URL)
	checkpoint := func() time.Time {
		t.Helper()
		channel, err := db.GetChannel(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return channel.FeedUpdatedAt
	}

	l.DB = interruptedPodcastRefresh{db}
	if err := l.NewPodcastSubscription(ctx, "listener", feed.URL); !errors.Is(err, context.Canceled) {
		t.Fatalf("interrupt initial import: %v", err)
	}
	if !checkpoint().IsZero() {
		t.Error("initial import was marked fresh before transcripts were saved")
	}
	if _, err := db.GetPodcastShow(ctx, id); !database.IsErrNotFound(err) {
		t.Errorf("incomplete show is discoverable: %v", err)
	}
	if _, err := db.FindSubscription(ctx, "listener", id); !database.IsErrNotFound(err) {
		t.Errorf("incomplete subscription was published: %v", err)
	}
	l.DB = db
	if err := l.NewPodcastSubscription(ctx, "listener", feed.URL); err != nil {
		t.Fatal(err)
	}
	previous := checkpoint()
	if previous.IsZero() {
		t.Fatal("initial retry did not publish a timestamp")
	}

	version.Store(2)
	l.DB = interruptedPodcastRefresh{db}
	if err := l.CachePodcastEpisodes(ctx, 10, id); !errors.Is(err, context.Canceled) {
		t.Fatalf("interrupt refresh: %v", err)
	}
	if !checkpoint().Equal(previous) {
		t.Error("interrupted refresh changed the previous checkpoint")
	}
	l.DB = db
	if err := l.CachePodcastEpisodes(ctx, 10, id); err != nil {
		t.Fatal(err)
	}
	transcript, err := db.GetPodcastTranscript(ctx, rss.EpisodeID(feed.URL, "one"))
	if err != nil || transcript.URL != "https://example.test/v2.vtt" {
		t.Fatalf("retry skipped the interrupted transcript: %+v, %v", transcript, err)
	}
	show, err := db.GetPodcastShow(ctx, id)
	if err != nil || show.Etag.String != `"v2"` || show.LastModified.String != time.Unix(2, 0).UTC().Format(http.TimeFormat) || !checkpoint().After(previous) {
		t.Fatalf("retry did not publish the new checkpoint: %+v, %v", show, err)
	}
}

type interruptedVideoRefresh struct{ database.Client }

func (interruptedVideoRefresh) UpsertVideos(context.Context, ...*models.Video) error {
	return context.Canceled
}

func TestCacheChannelVideosInterruptedRefreshRetriesFirstImport(t *testing.T) {
	is := is.New(t)
	l := podcastLogicFixture(t)
	db, ctx := l.DB, t.Context()
	is.NoErr(db.UpsertChannel(ctx, &models.Channel{ID: cacheTestChannelID}))
	httpClient := &http.Client{Transport: mock.Transport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/youtube/v3/playlistItems" {
			return nil, fmt.Errorf("unexpected request: %s", r.URL.Path)
		}
		// All uploads predate the overlap window after a successful refresh.
		return mock.Response(http.StatusOK, `{"items":[
			{"snippet":{"publishedAt":"2020-01-01T00:00:00Z","resourceId":{"videoId":"first000000"}}},
			{"snippet":{"publishedAt":"2019-12-21T00:00:00Z","resourceId":{"videoId":"age00000000"}}},
			{"snippet":{"publishedAt":"2019-12-01T00:00:00Z","resourceId":{"videoId":"older000000"}}}
		]}`), nil
	})}
	var attempts atomic.Int32
	metadata := mock.Metadata{GetVideo: func(_ context.Context, id string) (core.Video, error) {
		v := core.Video{ID: id, Title: "Video", ChannelID: cacheTestChannelID}
		v.Availability.Status = "OK"
		v.ContentKind.Kind = "video"
		if id == "age00000000" {
			v.Availability.Status = "LOGIN_REQUIRED"
			v.Availability.Reason = "Sign in to confirm your age"
		}
		if id == "older000000" && attempts.Add(1) <= 2 {
			v.Availability.Status = "LOGIN_REQUIRED"
			v.Availability.Messages = []string{"Sign in to confirm you’re not a bot"}
		}
		if id == "refused0000" {
			v.Availability.Status, v.Title = "UNPLAYABLE", ""
		}
		return v, nil
	}}
	var err error
	l.YouTube, err = youtube.NewClientWithHTTPClient("key", metadata, httpClient, nil)
	is.NoErr(err)

	l.DB = interruptedVideoRefresh{db}
	_, err = l.CacheChannelVideos(ctx, 3, cacheTestChannelID)
	is.True(errors.Is(err, context.Canceled))
	channel, err := db.GetChannel(ctx, cacheTestChannelID)
	is.NoErr(err)
	is.True(channel.FeedUpdatedAt.IsZero())

	l.DB = db
	updated, err := l.RefreshChannelFeed(ctx, cacheTestChannelID)
	is.NoErr(err)
	is.True(updated.IsZero())
	ids, err := db.GetCachedVideoIDs(ctx, cacheTestChannelID, 3)
	is.NoErr(err)
	is.Equal(ids, []string{"first000000"})
	channel, err = db.GetChannel(ctx, cacheTestChannelID)
	is.NoErr(err)
	is.True(channel.FeedUpdatedAt.IsZero())

	videos, err := l.CacheChannelVideos(ctx, 3, cacheTestChannelID)
	is.NoErr(err)
	is.Equal(len(videos), 1)
	is.Equal(videos[0].ID, "older000000")
	channel, err = db.GetChannel(ctx, cacheTestChannelID)
	is.NoErr(err)
	is.True(!channel.FeedUpdatedAt.IsZero())

	// A TV import can arrive after the cutoff, with a date but no time.
	is.NoErr(db.UpsertVideos(ctx,
		&models.Video{ID: "late0000000", ChannelID: cacheTestChannelID, Type: "video", Title: "TV"},
		&models.Video{ID: "refused0000", ChannelID: cacheTestChannelID, Type: "video", Title: "TV"},
	))
	httpClient.Transport = mock.Transport(func(*http.Request) (*http.Response, error) {
		return mock.Response(http.StatusOK, `{"items":[
			{"snippet":{"publishedAt":"2019-11-01T12:34:56Z","resourceId":{"videoId":"late0000000"}}},
			{"snippet":{"publishedAt":"2019-10-01T01:23:45Z","resourceId":{"videoId":"refused0000"}}}
		]}`), nil
	})
	l.YouTube, err = youtube.NewClientWithHTTPClient("key", metadata, httpClient, nil)
	is.NoErr(err)
	_, err = l.CacheChannelVideos(ctx, 3, cacheTestChannelID)
	is.NoErr(err)
	late, err := db.GetVideoByID(ctx, "late0000000")
	is.NoErr(err)
	is.Equal(late.PublishedAt.UTC().Format(time.RFC3339), "2019-11-01T12:34:56Z")
	refused, err := db.GetVideoByID(ctx, "refused0000")
	is.NoErr(err)
	is.Equal(refused.PublishedAt.UTC().Format(time.RFC3339), "2019-10-01T01:23:45Z")
	is.Equal(refused.Title, "TV")
	is.Equal(refused.Type, "video")
}

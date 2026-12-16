package logic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cufee/feedlr-yt/internal/api/rss"
	"github.com/cufee/feedlr-yt/internal/api/youtube"
	"github.com/cufee/feedlr-yt/internal/api/youtube/auth"
	"github.com/cufee/feedlr-yt/internal/database"
	"github.com/cufee/feedlr-yt/internal/database/models"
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
	err := db.UpsertConfiguration(ctx, models.AppConfiguration{ID: "youtube-oauth-store", Version: 1, Data: []byte(`{"token":{"Refresh":"refresh"}}`)})
	is.NoErr(err)
	httpClient := &http.Client{Transport: podcastChunkCacheTransport(func(r *http.Request) (*http.Response, error) {
		var body string
		switch r.URL.Path {
		case "/o/oauth2/token":
			body = `{"access_token":"token","expires_in":3600}`
		case "/youtube/v3/playlistItems":
			// A never-refreshed channel must include uploads older than the overlap window.
			body = `{"items":[{"snippet":{"title":"Video","publishedAt":"2020-01-01T00:00:00Z","resourceId":{"videoId":"first"}}}]}`
		case "/sw.js_data":
			device := make([]any, 17)
			device[16] = "version"
			data, _ := json.Marshal([]any{[]any{nil, nil, []any{[]any{device}, "web-key"}}})
			body = ")]}'" + string(data)
		case "/youtubei/v1/player":
			body = `{"streamingData":{"formats":[{"approxDurationMs":"600000"}]}}`
		default:
			return nil, fmt.Errorf("unexpected request: %s", r.URL.Path)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	session, err := auth.NewClientWithHTTPClient(db, httpClient, nil)
	is.NoErr(err)
	defer session.Close()
	done, err := session.Authenticate(ctx, false)
	is.NoErr(err)
	<-done
	l.YouTube, err = youtube.NewClientWithHTTPClient("key", session, httpClient, nil)
	is.NoErr(err)

	l.DB = interruptedVideoRefresh{db}
	_, err = l.CacheChannelVideos(ctx, 3, cacheTestChannelID)
	is.True(errors.Is(err, context.Canceled))
	channel, err := db.GetChannel(ctx, cacheTestChannelID)
	is.NoErr(err)
	is.True(channel.FeedUpdatedAt.IsZero())

	l.DB = db
	videos, err := l.CacheChannelVideos(ctx, 3, cacheTestChannelID)
	is.NoErr(err)
	is.Equal(len(videos), 1)
	is.Equal(videos[0].ID, "first")
	channel, err = db.GetChannel(ctx, cacheTestChannelID)
	is.NoErr(err)
	is.True(!channel.FeedUpdatedAt.IsZero())
}

package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cufee/feedlr-yt/internal/api/youtube"
	"github.com/cufee/feedlr-yt/internal/database/models"
)

func TestChapterCacheSharesWorkAcrossCanceledRequests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cache := newChapterCache(t.Context(), nil)
		var calls atomic.Int32
		cache.load = func(ctx context.Context, _ string, _ float64, _ string) (youtube.VideoTimeline, error) {
			calls.Add(1)
			time.Sleep(time.Second)
			if ctx.Err() != nil {
				return youtube.VideoTimeline{}, ctx.Err()
			}
			return youtube.VideoTimeline{Chapters: []youtube.Chapter{{Title: "Upstream"}}}, nil
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		cache.entries["partial"] = chapterCacheEntry{
			timeline: youtube.VideoTimeline{Storyboard: &youtube.Storyboard{Count: 6}},
			retryAt:  time.Now(), expires: time.Now().Add(time.Hour),
		}
		for i := range 8 {
			cache.get(ctx, fmt.Sprint(i), 60, "")
		}
		synctest.Wait()
		if partial := cache.get(t.Context(), "partial", 60, "0:00 Intro\n0:20 Middle\n0:40 End"); partial.Storyboard == nil || len(partial.Chapters) != 3 {
			t.Error("saturated cache dropped valid previews or newer description chapters")
		}
		if got := cache.get(t.Context(), "ninth", 60, "0:00 Intro\n0:20 Middle\n0:40 End"); len(got.Chapters) != 3 {
			t.Fatalf("saturated cache did not use description: %+v", got)
		}
		got := cache.get(t.Context(), "0", 60, "")
		synctest.Wait()
		if len(got.Chapters) != 1 || got.Chapters[0].Title != "Upstream" || calls.Load() != 8 {
			t.Fatalf("shared lookup: %+v, calls=%d", got, calls.Load())
		}
	})
}

func TestChapterCacheTimesOutAndRetriesAfterOneMinute(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cache := newChapterCache(t.Context(), nil)
		cache.load = func(ctx context.Context, _ string, _ float64, _ string) (youtube.VideoTimeline, error) {
			<-ctx.Done()
			return youtube.VideoTimeline{}, ctx.Err()
		}
		start := time.Now()
		got := cache.get(t.Context(), "video", 60, "0:00 Intro\n0:20 Middle\n0:40 End")
		if time.Since(start) != 8*time.Second || len(got.Chapters) != 3 || got.Chapters[2].End != 60 {
			t.Fatalf("timeout after %v: %+v", time.Since(start), got)
		}
		time.Sleep(59 * time.Second)
		if len(cache.peek("video").Chapters) != 3 {
			t.Fatal("failure was not cached")
		}
		time.Sleep(time.Second)
		cache.load = func(context.Context, string, float64, string) (youtube.VideoTimeline, error) {
			return youtube.VideoTimeline{Chapters: []youtube.Chapter{{Title: "Recovered"}}}, nil
		}
		if got := cache.get(t.Context(), "video", 60, ""); len(got.Chapters) != 1 || got.Chapters[0].Title != "Recovered" {
			t.Fatalf("did not retry: %+v", got)
		}
		for i := range 256 {
			cache.get(t.Context(), fmt.Sprint(i), 60, "")
		}
		if len(cache.entries) != 256 {
			t.Fatalf("cache size: %d", len(cache.entries))
		}
	})
}

type chapterTestDB struct {
	fakePlaybackDB
	video *models.Video
	err   error
}

func (d chapterTestDB) GetVideoByID(context.Context, string, ...string) (*models.Video, error) {
	return d.video, d.err
}

func TestChapterRouteValidatesVideoAndReturnsEmptyArray(t *testing.T) {
	for _, tc := range []struct {
		id    string
		video *models.Video
		err   error
		code  int
	}{
		{"bad", &models.Video{}, nil, 400},
		{"abcdefghijk", &models.Video{Type: "podcast_episode"}, nil, 400},
		{"abcdefghijk", nil, errors.New("database unavailable"), 503},
		{"abcdefghijk", &models.Video{Type: "video", Duration: 60}, nil, 200},
	} {
		cache := newChapterCache(t.Context(), nil)
		cache.load = func(context.Context, string, float64, string) (youtube.VideoTimeline, error) {
			return youtube.VideoTimeline{}, nil
		}
		app := mediaTestApp(t, &Media{db: &chapterTestDB{video: tc.video, err: tc.err}, cache: cache}, "owner")
		res := mediaRequest(app, httptest.NewRequest("GET", "/api/videos/"+tc.id+"/chapters", nil))
		if res.StatusCode != tc.code {
			t.Errorf("%s: got %d, want %d", tc.id, res.StatusCode, tc.code)
		}
		if tc.code == 200 {
			var result struct {
				Chapters []youtube.Chapter `json:"chapters"`
			}
			if json.NewDecoder(res.Body).Decode(&result) != nil || result.Chapters == nil {
				t.Fatal("no metadata must produce an empty JSON array")
			}
		}
		res.Body.Close()
	}
}

func TestChapterRouteRequiresAuthenticationIncludingThumbnails(t *testing.T) {
	app := mediaTestApp(t, &Media{service: &fakePlayback{}, db: &fakePlaybackDB{}}, "")
	for _, method := range []string{"GET", "HEAD"} {
		for _, path := range []string{"/api/videos/abcdefghijk/chapters", "/api/videos/abcdefghijk/chapters/0/thumbnail", "/api/videos/abcdefghijk/storyboards/0/thumbnail"} {
			res := mediaRequest(app, httptest.NewRequest(method, path, nil))
			res.Body.Close()
			if res.StatusCode != 401 {
				t.Fatalf("%s %s bypassed authentication: %d", method, path, res.StatusCode)
			}
		}
	}
}

func TestChapterCacheMissingClientUsesStoredDescription(t *testing.T) {
	chapters := newChapterCache(t.Context(), nil).get(context.Background(), "abcdefghijk", 60, "0:00 Intro\n0:20 Middle\n0:40 End")
	if len(chapters.Chapters) != 3 || chapters.Chapters[2].End != 60 {
		t.Fatalf("fallback missing: %+v", chapters)
	}
}

func TestChapterCachePreservesStoryboardsWithoutChapters(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cache := newChapterCache(t.Context(), nil)
		var calls int
		cache.load = func(context.Context, string, float64, string) (youtube.VideoTimeline, error) {
			calls++
			return youtube.VideoTimeline{Storyboard: &youtube.Storyboard{Count: 6}}, nil
		}
		cache.get(t.Context(), "video", 60, "")
		time.Sleep(6*time.Hour - time.Second)
		if cache.peek("video").Storyboard == nil {
			t.Fatal("storyboard-only metadata expired early")
		}
		time.Sleep(time.Second)
		got := cache.get(t.Context(), "video", 60, "0:00 Intro\n0:20 Middle\n0:40 End")
		if calls != 2 || got.Storyboard == nil || len(got.Chapters) != 3 {
			t.Fatalf("refresh lost storyboard or description: %+v, calls=%d", got, calls)
		}
	})
}

func TestChapterRetriesKeepExistingPreviewSheetsUntilExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cache := newChapterCache(t.Context(), nil)
		calls := 0
		cache.load = func(context.Context, string, float64, string) (youtube.VideoTimeline, error) {
			calls++
			if calls == 1 {
				return youtube.VideoTimeline{Storyboard: &youtube.Storyboard{Sheets: []string{"sheet"}}}, errors.New("missing watch page")
			}
			return youtube.VideoTimeline{}, context.DeadlineExceeded
		}
		cache.get(t.Context(), "video", 60, "")
		time.Sleep(time.Minute)
		if cache.peek("video").Storyboard == nil {
			t.Fatal("a viewer still scrubbing lost the preview sheets")
		}
		if cache.get(t.Context(), "video", 60, "").Storyboard == nil || calls != 2 {
			t.Fatal("expected to retry missing chapters without losing the previews")
		}
		time.Sleep(6*time.Hour - time.Minute)
		if cache.peek("video").Storyboard != nil {
			t.Fatal("retry extended the life of expired sheets")
		}
	})
}

func TestUnconfirmedChaptersRetryOnceThenBackOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cache := newChapterCache(t.Context(), nil)
		calls := 0
		cache.load = func(context.Context, string, float64, string) (youtube.VideoTimeline, error) {
			calls++
			return youtube.VideoTimeline{ChaptersUnconfirmed: true, Storyboard: &youtube.Storyboard{Count: 6}}, nil
		}
		for _, step := range []struct {
			delay time.Duration
			want  int
		}{{0, 1}, {time.Minute, 2}, {time.Hour - time.Second, 2}, {time.Second, 3}} {
			time.Sleep(step.delay)
			if got := cache.get(t.Context(), "video", 60, ""); calls != step.want || got.Storyboard == nil {
				t.Fatalf("after %v: calls=%d, want %d with previews", step.delay, calls, step.want)
			}
		}
	})
}

func TestChapterRouteReturnsCachedStoryboardWithoutChapters(t *testing.T) {
	cache := newChapterCache(t.Context(), nil)
	var calls int
	cache.load = func(context.Context, string, float64, string) (youtube.VideoTimeline, error) {
		calls++
		return youtube.VideoTimeline{Storyboard: &youtube.Storyboard{Duration: 60, Interval: 10, Count: 6, Width: 160, Height: 90, Columns: 3, Rows: 2, Sheets: []string{"https://i.ytimg.com/sb/abcdefghijk/storyboard3_L0/M0.jpg"}}}, nil
	}
	app := mediaTestApp(t, &Media{db: &chapterTestDB{video: &models.Video{Type: "video", Duration: 60}}, cache: cache}, "owner")
	for range 2 {
		res := mediaRequest(app, httptest.NewRequest(http.MethodGet, "/api/videos/abcdefghijk/chapters", nil))
		var timeline youtube.VideoTimeline
		decodeErr := json.NewDecoder(res.Body).Decode(&timeline)
		res.Body.Close()
		if res.StatusCode != http.StatusOK || decodeErr != nil || timeline.Chapters == nil || len(timeline.Chapters) != 0 || timeline.Storyboard == nil || timeline.Storyboard.Count != 6 || len(timeline.Storyboard.Sheets) != 1 {
			t.Fatalf("storyboard-only route: status %d, metadata %+v, error %v", res.StatusCode, timeline, decodeErr)
		}
	}
	if calls != 1 {
		t.Fatalf("metadata route did not share cache: %d upstream requests", calls)
	}
}

type chapterTestThumbnailClient struct {
	urls []string
	err  error
}

func (client *chapterTestThumbnailClient) GetChapterThumbnail(_ context.Context, url string) ([]byte, string, error) {
	client.urls = append(client.urls, url)
	return []byte("image bytes"), "image/jpeg", client.err
}

func TestThumbnailUsesOnlyCachedURLs(t *testing.T) {
	const sheetURL = "https://i.ytimg.com/sb/abcdefghijk/storyboard3_L0/M1.jpg?sigh=signature"
	const large = "https://i.ytimg.com/large.jpg"
	cache := newChapterCache(t.Context(), nil)
	cache.entries["abcdefghijk"] = chapterCacheEntry{expires: time.Now().Add(time.Hour), timeline: youtube.VideoTimeline{
		Storyboard: &youtube.Storyboard{Sheets: []string{"https://i.ytimg.com/unused.jpg", sheetURL}},
		Chapters: []youtube.Chapter{{Thumbnails: []youtube.ChapterThumbnail{
			{Width: 80, URL: "https://i.ytimg.com/small.jpg"}, {Width: 480, URL: large}, {Width: 160, URL: "https://i.ytimg.com/medium.jpg"},
		}}},
	}}
	client := &chapterTestThumbnailClient{}
	app := mediaTestApp(t, &Media{cache: cache, thumbnailClient: client}, "owner")
	for _, tc := range []struct{ method, path, url string }{
		{"GET", "storyboards/1", sheetURL}, {"HEAD", "storyboards/1", sheetURL}, {"GET", "chapters/0", large},
	} {
		client.urls = nil
		method := tc.method
		req := httptest.NewRequest(method, "/api/videos/abcdefghijk/"+tc.path+"/thumbnail?url=https://example.com/ignored.jpg", nil)
		res := mediaRequest(app, req)
		body, err := io.ReadAll(res.Body)
		res.Body.Close()
		if err != nil || res.StatusCode != http.StatusOK || res.Header.Get("Content-Type") != "image/jpeg" || res.Header.Get("X-Content-Type-Options") != "nosniff" || res.Header.Get("Cache-Control") != "private, max-age=3600" {
			t.Fatalf("bad %s thumbnail response: %+v, %v", method, res, err)
		}
		if method == http.MethodGet && string(body) != "image bytes" || method == http.MethodHead && len(body) != 0 {
			t.Fatalf("bad %s image body: %q", method, body)
		}
		if len(client.urls) != 1 || client.urls[0] != tc.url {
			t.Fatalf("%s: fetched %v, want %s", tc.path, client.urls, tc.url)
		}
	}
}

func TestStoryboardThumbnailRejectsInvalidOrUnavailableSheets(t *testing.T) {
	for _, tc := range []struct {
		name       string
		id         string
		index      string
		storyboard *youtube.Storyboard
		expired    bool
		code       int
	}{
		{name: "invalid video", id: "bad", index: "0", code: 400},
		{name: "negative index", id: "abcdefghijk", index: "-1", code: 400},
		{name: "non-numeric index", id: "abcdefghijk", index: "abc", code: 400},
		{name: "overflow index", id: "abcdefghijk", index: "99999999999999999999999", code: 400},
		{name: "missing metadata", id: "lmnopqrstuv", index: "0", code: 404},
		{name: "no storyboard", id: "abcdefghijk", index: "0", code: 404},
		{name: "empty sheets", id: "abcdefghijk", index: "0", storyboard: &youtube.Storyboard{}, code: 404},
		{name: "out of range", id: "abcdefghijk", index: "1", storyboard: &youtube.Storyboard{Sheets: []string{"https://i.ytimg.com/sheet.jpg"}}, code: 404},
		{name: "empty URL", id: "abcdefghijk", index: "0", storyboard: &youtube.Storyboard{Sheets: []string{""}}, code: 404},
		{name: "expired metadata", id: "abcdefghijk", index: "0", storyboard: &youtube.Storyboard{Sheets: []string{"https://i.ytimg.com/sheet.jpg"}}, expired: true, code: 404},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cache := newChapterCache(t.Context(), nil)
			expiry := time.Now().Add(time.Hour)
			if tc.expired {
				expiry = time.Now().Add(-time.Second)
			}
			cache.entries["abcdefghijk"] = chapterCacheEntry{timeline: youtube.VideoTimeline{Storyboard: tc.storyboard}, expires: expiry}
			client := &chapterTestThumbnailClient{}
			app := mediaTestApp(t, &Media{cache: cache, thumbnailClient: client}, "owner")
			res := mediaRequest(app, httptest.NewRequest(http.MethodGet, "/api/videos/"+tc.id+"/storyboards/"+tc.index+"/thumbnail", nil))
			res.Body.Close()
			if res.StatusCode != tc.code || len(client.urls) != 0 {
				t.Fatalf("status %d, want %d; unexpected image fetches %v", res.StatusCode, tc.code, client.urls)
			}
		})
	}
}

func TestStoryboardThumbnailUpstreamFailure(t *testing.T) {
	cache := newChapterCache(t.Context(), nil)
	cache.entries["abcdefghijk"] = chapterCacheEntry{timeline: youtube.VideoTimeline{Storyboard: &youtube.Storyboard{Sheets: []string{"https://i.ytimg.com/sheet.jpg"}}}, expires: time.Now().Add(time.Hour)}
	app := mediaTestApp(t, &Media{cache: cache, thumbnailClient: &chapterTestThumbnailClient{err: errors.New("image unavailable")}}, "owner")
	res := mediaRequest(app, httptest.NewRequest(http.MethodGet, "/api/videos/abcdefghijk/storyboards/0/thumbnail", nil))
	res.Body.Close()
	if res.StatusCode != http.StatusBadGateway {
		t.Fatalf("upstream image failure returned %d", res.StatusCode)
	}
}

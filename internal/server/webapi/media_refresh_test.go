package webapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aarondl/null/v9"
	"github.com/cufee/feedlr-yt/internal/api/youtube"
	"github.com/cufee/feedlr-yt/internal/database/models"
	"github.com/cufee/feedlr-yt/internal/logic"
	"go.laravel.com/db"
	"go.laravel.com/db/postgres"
)

func installMediaRefreshAPI(t *testing.T, f *fixture, fetch func(context.Context, string) (*youtube.VideoDetails, error)) *API {
	t.Helper()
	library := &logic.Library{DB: f.db, Podcasts: logic.NewPodcasts(nil, nil, nil)}
	a := New(library, nil, nil, nil, nil, nil)
	a.fetchVideoMetadata = fetch
	f.app = apiApp(t, a)
	return a
}

func cacheRefreshVideo(t *testing.T, f *fixture, id, kind string, age time.Duration, duration int64) *models.Video {
	t.Helper()
	now := time.Now().Truncate(time.Microsecond) // Postgres keeps microseconds.
	v := &models.Video{
		ID: id, ChannelID: "show", Type: kind, Title: "Cached title", Description: "Cached description", Duration: duration,
		CreatedAt: now.Add(-48 * time.Hour), PublishedAt: now.Add(-24 * time.Hour),
	}
	if kind == "podcast_episode" {
		v.MediaURL = null.StringFrom("https://example.test/audio.mp3")
	}
	if err := f.db.UpsertVideos(t.Context(), v); err != nil {
		t.Fatal(err)
	}
	// UpsertVideos stamps the current time. Backdate the persisted row for the refresh recheck.
	conn, err := db.Open(db.Config{URL: f.dbURL}, postgres.Driver)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	v.UpdatedAt = now.Add(-age)
	updated, err := db.Table("videos").On(conn).WhereEq("id", id).Update(t.Context(), db.Values{"updated_at": v.UpdatedAt})
	if err != nil || updated != 1 {
		t.Fatalf("backdate %s: updated %d rows, error: %v", id, updated, err)
	}
	return v
}

func archivedStreamDetails(id string) *youtube.VideoDetails {
	return &youtube.VideoDetails{
		Video:     youtube.Video{ID: id, Type: youtube.VideoTypeStreamRecording, Title: "Archived stream", Duration: 9915},
		ChannelID: "provider-channel", Duration: 9915,
	}
}

func TestMediaRefreshesStaleStreamBeforeResponding(t *testing.T) {
	f := newFixture(t)
	cached := cacheRefreshVideo(t, f, "yIcNy60mcAg", "upcoming_stream", 2*time.Hour, 0)
	calls := 0
	installMediaRefreshAPI(t, f, func(ctx context.Context, id string) (*youtube.VideoDetails, error) {
		calls++
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) <= 0 || time.Until(deadline) > 5*time.Second {
			t.Errorf("metadata fetch must have a bounded deadline: %v, %v", deadline, ok)
		}
		return archivedStreamDetails(id), nil
	})

	res, value := f.request(t, "GET", "/media/yIcNy60mcAg", "", "", "")
	item := value.(map[string]any)["item"].(map[string]any)
	if res.StatusCode != 200 || item["type"] != "stream_recording" || item["durationSeconds"] != float64(9915) {
		t.Fatalf("first response still used stale upcoming metadata: %d %#v", res.StatusCode, value)
	}
	stored, err := f.db.GetVideoByID(context.Background(), "yIcNy60mcAg")
	if err != nil || stored.Type != "stream_recording" || stored.Duration != 9915 || stored.ChannelID != "show" {
		t.Fatalf("subsequent playback must see the refreshed recording: %+v, %v", stored, err)
	}
	if !stored.PublishedAt.Equal(cached.PublishedAt) {
		t.Fatalf("refresh without a publication date lost the cached date: %+v", stored)
	}
	f.request(t, "GET", "/media/yIcNy60mcAg", "", "", "")
	if calls != 1 {
		t.Fatalf("fresh metadata fetched again: %d calls", calls)
	}
}

func TestMediaMetadataRefreshSurvivesFirstViewerDisconnect(t *testing.T) {
	f := newFixture(t)
	cached := cacheRefreshVideo(t, f, "video000001", "upcoming_stream", 2*time.Hour, 0)
	var viewers sync.WaitGroup
	defer viewers.Wait()
	started := make(chan context.Context, 2)
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	var calls atomic.Int32
	installMediaRefreshAPI(t, f, func(ctx context.Context, id string) (*youtube.VideoDetails, error) {
		calls.Add(1)
		started <- ctx
		select {
		case <-release:
			return archivedStreamDetails(id), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	view := func(ctx context.Context) <-chan *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(ctx, "GET", "http://example.com/api/v1/media/"+cached.ID, nil)
		done := make(chan *httptest.ResponseRecorder, 1)
		viewers.Go(func() {
			w := httptest.NewRecorder()
			f.app.ServeHTTP(w, req)
			done <- w
		})
		return done
	}
	type requestKey struct{}
	ctx, disconnect := context.WithCancel(context.WithValue(t.Context(), requestKey{}, "first"))
	defer disconnect()
	first := view(ctx)
	var provider context.Context
	select {
	case provider = <-started:
	case <-time.After(time.Second):
		t.Fatal("first viewer did not start the refresh")
	}
	second := view(t.Context())
	select {
	case <-second:
		t.Fatal("second viewer did not wait for the refresh")
	case <-time.After(30 * time.Millisecond):
	}
	disconnect()
	select {
	case <-first:
	case <-time.After(time.Second):
		t.Fatal("disconnected viewer kept waiting for the provider")
	}
	if provider.Err() != nil || provider.Value(requestKey{}) != "first" {
		t.Fatalf("shared work should retain request values but not cancellation: %v", provider.Err())
	}
	unblock()
	select {
	case w := <-second:
		var detail MediaDetail
		if err := json.Unmarshal(w.Body.Bytes(), &detail); err != nil || w.Code != 200 || detail.Item.Type != "stream_recording" || calls.Load() != 1 {
			t.Fatalf("second viewer got %d %s after %d provider calls: %v", w.Code, w.Body, calls.Load(), err)
		}
	case <-time.After(time.Second):
		t.Fatal("second viewer never received the refreshed video")
	}
}

func TestMediaMetadataRefreshFreshnessAndPodcasts(t *testing.T) {
	for _, tc := range []struct {
		name, kind string
		age        time.Duration
		wantCalls  int
	}{
		{"fresh upcoming", "upcoming_stream", 30 * time.Minute, 0},
		{"fresh live", "live_stream", 30 * time.Minute, 0},
		{"fresh recording", "stream_recording", 30 * time.Minute, 0},
		{"fresh video", "video", 5 * time.Hour, 0},
		{"stale recording", "stream_recording", 2 * time.Hour, 1},
		{"stale video", "video", 7 * time.Hour, 1},
		{"old podcast", "podcast_episode", 48 * time.Hour, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			v := cacheRefreshVideo(t, f, "video000001", tc.kind, tc.age, 120)
			calls := 0
			a := installMediaRefreshAPI(t, f, func(ctx context.Context, id string) (*youtube.VideoDetails, error) {
				calls++
				return archivedStreamDetails(id), nil
			})
			a.refreshMediaMetadata(context.Background(), v)
			if calls != tc.wantCalls {
				t.Fatalf("got %d provider calls, want %d", calls, tc.wantCalls)
			}
		})
	}
}

func TestMediaMetadataRefreshPreservesCachedData(t *testing.T) {
	for _, tc := range []struct {
		name    string
		kind    string
		details *youtube.VideoDetails
		err     error
	}{
		{name: "provider error", kind: "stream_recording", err: errors.New("provider unavailable")},
		{name: "deadline", kind: "stream_recording", err: context.DeadlineExceeded},
		{name: "missing metadata", kind: "stream_recording"},
		{name: "wrong video", kind: "stream_recording", details: archivedStreamDetails("another0000")},
		{name: "degraded metadata", kind: "stream_recording", details: &youtube.VideoDetails{Video: youtube.Video{ID: "video000001", Type: youtube.VideoTypeFailed}}},
		{name: "short classification", kind: "short", details: &youtube.VideoDetails{Video: youtube.Video{ID: "video000001", Type: youtube.VideoTypeVideo}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			cached := cacheRefreshVideo(t, f, "video000001", tc.kind, 7*time.Hour, 120)
			installMediaRefreshAPI(t, f, func(context.Context, string) (*youtube.VideoDetails, error) {
				return tc.details, tc.err
			})
			res, value := f.request(t, "GET", "/media/video000001", "", "", "")
			item := value.(map[string]any)["item"].(map[string]any)
			if res.StatusCode != 200 || item["type"] != tc.kind || item["durationSeconds"] != float64(120) || item["title"] != cached.Title {
				t.Fatalf("cached metadata was lost: %d %#v", res.StatusCode, value)
			}
			if tc.err != nil || tc.details == nil || tc.details.ID != cached.ID || tc.details.Type == youtube.VideoTypeFailed {
				stored, err := f.db.GetVideoByID(context.Background(), cached.ID)
				if err != nil || stored.Description != cached.Description || !stored.PublishedAt.Equal(cached.PublishedAt) || !stored.UpdatedAt.Equal(cached.UpdatedAt) {
					t.Fatalf("failed refresh changed cached metadata: %+v, %v", stored, err)
				}
			}
		})
	}
}

func TestMediaMetadataRefreshAcceptsPrivateVideo(t *testing.T) {
	f := newFixture(t)
	cached := cacheRefreshVideo(t, f, "video000001", "video", 7*time.Hour, 120)
	a := installMediaRefreshAPI(t, f, func(context.Context, string) (*youtube.VideoDetails, error) {
		return &youtube.VideoDetails{Video: youtube.Video{ID: cached.ID, Type: youtube.VideoTypePrivate}}, nil
	})
	a.refreshMediaMetadata(context.Background(), cached)
	stored, err := f.db.GetVideoByID(context.Background(), cached.ID)
	if err != nil || stored.Type != "private" || !stored.Private || stored.Description != "" || !stored.PublishedAt.Equal(cached.PublishedAt) {
		t.Fatalf("legitimate private metadata was not accepted: %+v, %v", stored, err)
	}
}

func TestMediaMetadataRefreshCoalescesAndBoundsProviderWork(t *testing.T) {
	f := newFixture(t)
	videos := make([]*models.Video, 5)
	for i := range videos {
		videos[i] = cacheRefreshVideo(t, f, fmt.Sprintf("video%06d", i), "upcoming_stream", 2*time.Hour, 0)
	}
	started := make(chan string, 16)
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	var calls atomic.Int64
	a := installMediaRefreshAPI(t, f, func(ctx context.Context, id string) (*youtube.VideoDetails, error) {
		calls.Add(1)
		started <- id
		select {
		case <-release:
			return archivedStreamDetails(id), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	var wg sync.WaitGroup
	start := func(v *models.Video) {
		wg.Go(func() { a.refreshMediaMetadata(context.Background(), v) })
	}
	for _, v := range videos[:4] {
		start(v)
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("provider refresh did not start")
		}
	}
	for range 8 {
		start(videos[0])
	}
	coalescedDone := make(chan struct{})
	wg.Go(func() {
		a.refreshMediaMetadata(context.Background(), videos[0])
		close(coalescedDone)
	})
	select {
	case <-coalescedDone:
		t.Fatal("concurrent viewers did not wait for the shared video refresh")
	case <-time.After(30 * time.Millisecond):
	}
	overflowDone := make(chan struct{})
	go func() {
		a.refreshMediaMetadata(context.Background(), videos[4])
		close(overflowDone)
	}()
	select {
	case <-overflowDone:
	case <-time.After(time.Second):
		t.Fatal("refresh beyond the concurrency limit blocked the request")
	}
	unblock()
	wg.Wait()
	if calls.Load() != 4 {
		t.Fatalf("duplicate or excess provider work: %d calls", calls.Load())
	}
	for _, v := range videos[:4] {
		stored, err := f.db.GetVideoByID(context.Background(), v.ID)
		if err != nil || stored.Type != "stream_recording" || stored.Duration != 9915 {
			t.Fatalf("coalesced refresh did not persist metadata: %+v, %v", stored, err)
		}
	}
}

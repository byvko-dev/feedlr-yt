package webapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aarondl/null/v9"
	"github.com/cufee/feedlr-yt/internal/api/youtube"
	"github.com/cufee/feedlr-yt/internal/api/youtube/core"
	"github.com/cufee/feedlr-yt/internal/database/models"
	"github.com/cufee/feedlr-yt/tests/mock"
	"go.laravel.com/db"
)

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
	v.UpdatedAt = now.Add(-age)
	updated, err := db.Table("videos").On(f.conn).WhereEq("id", id).Update(t.Context(), db.Values{"updated_at": v.UpdatedAt})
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
	f.api.fetchVideoMetadata = func(ctx context.Context, id string) (*youtube.VideoDetails, error) {
		calls++
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) <= 0 || time.Until(deadline) > 5*time.Second {
			t.Errorf("metadata fetch must have a bounded deadline: %v, %v", deadline, ok)
		}
		return archivedStreamDetails(id), nil
	}

	res, value := f.request(t, "GET", "/media/yIcNy60mcAg", "", "", "")
	f.check(t, value, "MediaDetail")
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

type refreshWaiter struct {
	context.Context
	joined chan struct{}
	once   sync.Once
}

// refreshMediaMetadata selects on Done only after joining the in-flight fetch.
func (w *refreshWaiter) Done() <-chan struct{} {
	w.once.Do(func() { close(w.joined) })
	return w.Context.Done()
}

func TestMediaMetadataRefreshSharesAndBoundsProviderWork(t *testing.T) {
	f := newFixture(t)
	var videos [5]*models.Video
	for i := range videos {
		videos[i] = cacheRefreshVideo(t, f, fmt.Sprintf("video%06d", i), "upcoming_stream", 2*time.Hour, 0)
	}
	var viewers sync.WaitGroup
	defer viewers.Wait()
	started := make(chan context.Context, 6)
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	var calls atomic.Int32
	f.api.fetchVideoMetadata = func(ctx context.Context, id string) (*youtube.VideoDetails, error) {
		calls.Add(1)
		started <- ctx
		select {
		case <-release:
			return archivedStreamDetails(id), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	view := func(ctx context.Context, id string) <-chan *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(ctx, "GET", "http://example.com/api/v1/media/"+id, nil)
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
	var pending []<-chan *httptest.ResponseRecorder
	var firstProvider context.Context
	for i, video := range videos[:4] {
		pending = append(pending, view(ctx, video.ID))
		select {
		case provider := <-started:
			if i == 0 {
				firstProvider = provider
				ctx = t.Context()
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("refresh did not start for %s", video.ID)
		}
	}
	waiter := &refreshWaiter{Context: t.Context(), joined: make(chan struct{})}
	second := make(chan struct{})
	viewers.Go(func() {
		f.api.refreshMediaMetadata(waiter, videos[0])
		close(second)
	})
	select {
	case <-waiter.joined:
	case <-time.After(3 * time.Second):
		t.Fatal("second viewer did not join the refresh")
	}
	disconnect()
	select {
	case <-pending[0]:
	case <-time.After(3 * time.Second):
		t.Fatal("disconnected viewer kept waiting for the provider")
	}
	if firstProvider.Err() != nil || firstProvider.Value(requestKey{}) != "first" {
		t.Fatal("shared refresh must keep request values without inheriting cancellation")
	}
	// A new video must return cached data while another viewer of the first video waits.
	overflow := view(t.Context(), videos[4].ID)
	select {
	case <-second:
		t.Fatal("second viewer did not wait for the shared refresh")
	case w := <-overflow:
		var detail MediaDetail
		if err := json.Unmarshal(w.Body.Bytes(), &detail); err != nil || w.Code != 200 || detail.Item.Type != "upcoming_stream" {
			t.Fatalf("overflow: %d %s (%v)", w.Code, w.Body, err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("overflow request blocked on the provider")
	}
	unblock()
	select {
	case <-second:
	case <-time.After(3 * time.Second):
		t.Fatal("second viewer still waiting after refresh")
	}
	pending[0] = view(t.Context(), videos[0].ID)
	for i, result := range pending {
		w := <-result
		var detail MediaDetail
		if err := json.Unmarshal(w.Body.Bytes(), &detail); err != nil || w.Code != 200 || detail.Item.ID != videos[i].ID || detail.Item.Type != "stream_recording" {
			t.Fatalf("%s: %d %s (%v)", videos[i].ID, w.Code, w.Body, err)
		}
	}
	if calls.Load() != 4 {
		t.Fatalf("duplicate or excess provider work: %d calls", calls.Load())
	}
}

func TestMediaMetadataRefreshFreshnessAndPodcasts(t *testing.T) {
	f := newFixture(t)
	for i, tc := range []struct {
		name, kind string
		age        time.Duration
		wantCalls  int
	}{
		{"fresh live", "live_stream", 30 * time.Minute, 0},
		{"stale live", "live_stream", 2 * time.Hour, 1},
		{"fresh video", "video", 5 * time.Hour, 0},
		{"stale recording", "stream_recording", 2 * time.Hour, 1},
		{"stale video", "video", 7 * time.Hour, 1},
		{"old podcast", "podcast_episode", 48 * time.Hour, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := cacheRefreshVideo(t, f, fmt.Sprintf("video%06d", i), tc.kind, tc.age, 120)
			calls := 0
			f.api.fetchVideoMetadata = func(ctx context.Context, id string) (*youtube.VideoDetails, error) {
				calls++
				return archivedStreamDetails(id), nil
			}
			res, value := f.request(t, "GET", "/media/"+v.ID, "", "", "")
			if res.StatusCode != 200 || calls != tc.wantCalls {
				t.Fatalf("got %d provider calls, want %d: %d %#v", calls, tc.wantCalls, res.StatusCode, value)
			}
		})
	}
}

func TestMediaMetadataRefreshPreservesCachedData(t *testing.T) {
	f := newFixture(t)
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
		{name: "missing type", kind: "stream_recording", details: &youtube.VideoDetails{Video: youtube.Video{ID: "video000001", Title: "Incomplete"}}},
		{name: "degraded metadata", kind: "stream_recording", details: &youtube.VideoDetails{Video: youtube.Video{ID: "video000001", Type: youtube.VideoTypeFailed}}},
		{name: "short classification", kind: "short", details: &youtube.VideoDetails{Video: youtube.Video{ID: "video000001", Type: youtube.VideoTypeVideo}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cached := cacheRefreshVideo(t, f, "video000001", tc.kind, 7*time.Hour, 120)
			calls := 0
			f.api.fetchVideoMetadata = func(context.Context, string) (*youtube.VideoDetails, error) {
				calls++
				return tc.details, tc.err
			}
			res, value := f.request(t, "GET", "/media/video000001", "", "", "")
			if res.StatusCode != 200 || calls != 1 {
				t.Fatalf("expected one refresh attempt, got %d: %d %#v", calls, res.StatusCode, value)
			}
			item := value.(map[string]any)["item"].(map[string]any)
			if item["type"] != tc.kind || item["durationSeconds"] != float64(120) || item["title"] != cached.Title {
				t.Fatalf("cached metadata was lost: %d %#v", res.StatusCode, value)
			}
			if tc.kind != "short" {
				stored, err := f.db.GetVideoByID(context.Background(), cached.ID)
				if err != nil || stored.Description != cached.Description || !stored.PublishedAt.Equal(cached.PublishedAt) || !stored.UpdatedAt.Equal(cached.UpdatedAt) {
					t.Fatalf("failed refresh changed cached metadata: %+v, %v", stored, err)
				}
			}
		})
	}
}

func TestMediaRefreshKeepsPrecisePublishTime(t *testing.T) {
	f := newFixture(t)
	cached := cacheRefreshVideo(t, f, "video000001", "video", 7*time.Hour, 120)
	metadata := mock.Metadata{GetVideo: func(_ context.Context, id string) (core.Video, error) {
		v := core.Video{ID: id, Title: "New title", ChannelID: "UCYO_jab_esuFRV4b17AJtAw", PublishedDate: cached.PublishedAt.UTC().Format(time.DateOnly)}
		v.Availability.Status = "OK"
		v.ContentKind.Kind = "video"
		return v, nil
	}}
	client, err := youtube.NewClientWithHTTPClient("test", metadata, &http.Client{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	f.api.library.YouTube = client
	f.request(t, "GET", "/media/"+cached.ID, "", "", "")
	stored, err := f.db.GetVideoByID(t.Context(), cached.ID)
	if err != nil || stored.Title != "New title" || !stored.PublishedAt.Equal(cached.PublishedAt) {
		t.Fatalf("date-only refresh changed the upload time: %+v, %v", stored, err)
	}
}

func TestMediaMetadataRefreshAcceptsPrivateVideo(t *testing.T) {
	f := newFixture(t)
	cached := cacheRefreshVideo(t, f, "video000001", "video", 7*time.Hour, 120)
	f.api.fetchVideoMetadata = func(context.Context, string) (*youtube.VideoDetails, error) {
		return &youtube.VideoDetails{Video: youtube.Video{ID: cached.ID, Type: youtube.VideoTypePrivate}}, nil
	}
	res, value := f.request(t, "GET", "/media/"+cached.ID, "", "", "")
	if res.StatusCode != 200 || value.(map[string]any)["item"].(map[string]any)["type"] != "private" {
		t.Fatalf("private metadata: %d %#v", res.StatusCode, value)
	}
	stored, err := f.db.GetVideoByID(context.Background(), cached.ID)
	if err != nil || stored.Type != "private" || !stored.Private || stored.Description != "" || !stored.PublishedAt.Equal(cached.PublishedAt) {
		t.Fatalf("legitimate private metadata was not accepted: %+v, %v", stored, err)
	}
}

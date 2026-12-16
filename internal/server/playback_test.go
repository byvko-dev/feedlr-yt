package server

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cufee/feedlr-yt/internal/database"
	"github.com/cufee/feedlr-yt/internal/database/models"
	"github.com/cufee/feedlr-yt/internal/playback"
	"github.com/cufee/feedlr-yt/internal/sessions"
	"go.laravel.com/auth"
	"go.laravel.com/routing"
	"go.laravel.com/web"
)

func withViewer(r *web.Request, id string) *web.Request {
	return r.WithContext(auth.WithUser(r.Context(), &sessions.Viewer{ID: id}))
}

type fakePlayback struct {
	resolves   int
	prefetched []string
	open       func(context.Context, string, string, string, string, string) (*http.Response, error)
}

func (f *fakePlayback) Resolve(context.Context, string, string) playback.Result {
	f.resolves++
	return playback.Result{Mode: "native", Reason: "ready", ManifestURL: "/api/playback/token/manifest.m3u8"}
}
func (f *fakePlayback) ResolveAudioTrack(ctx context.Context, user, video string, track playback.AudioTrack) playback.Result {
	result := f.Resolve(ctx, user, video)
	result.AudioOnly = true
	result.AudioTracks = []playback.AudioTrack{track}
	result.SelectedAudio = &track
	return result
}
func (f *fakePlayback) Prefetch(user, id string) { f.prefetched = append(f.prefetched, user+":"+id) }
func (f *fakePlayback) Available() bool          { return true }
func (f *fakePlayback) Close()                   {}
func (f *fakePlayback) Manifest(user, session string) ([]byte, error) {
	if user != "owner" {
		return nil, playback.ErrForbidden
	}
	return []byte("#EXTM3U\n"), nil
}
func (f *fakePlayback) OpenMedia(ctx context.Context, user, session, resource, method, byteRange string) (*http.Response, error) {
	return f.open(ctx, user, session, resource, method, byteRange)
}

type fakePlaybackDB struct {
	database.Client
	progress int64
	duration int64
	kind     string
}

func (d *fakePlaybackDB) GetUserViews(context.Context, string, ...string) ([]*models.View, error) {
	return []*models.View{{VideoID: "abcdefghijk", Progress: d.progress}}, nil
}
func (d *fakePlaybackDB) GetVideoByID(context.Context, string, ...database.VideoQuery) (*models.Video, error) {
	return &models.Video{Duration: d.duration, Type: d.kind}, nil
}

func mediaTestApp(t *testing.T, m *Media, user string) *web.Kernel {
	t.Helper()
	route := routing.New()
	if user != "" {
		route = route.Middleware(web.MiddlewareFunc(func(r *web.Request, next web.Next) *web.Response {
			return next(withViewer(r, user))
		}))
	}
	m.Register(route)
	handler, err := route.Handler()
	if err != nil {
		t.Fatal(err)
	}
	return &web.Kernel{Handler: handler}
}

func mediaRequest(app http.Handler, req *http.Request) *http.Response {
	recorder := httptest.NewRecorder()
	app.ServeHTTP(recorder, req)
	return recorder.Result()
}

func TestPlaybackResolutionUsesFreshProgressAndManualBypass(t *testing.T) {
	service := &fakePlayback{}
	db := &fakePlaybackDB{progress: 123, duration: 600, kind: "video"}
	app := mediaTestApp(t, &Media{service: service, db: db}, "owner")
	for _, tc := range []struct {
		body     string
		progress int64
		want     string
	}{
		{`{"mode":"iframe"}`, 123, `"progress":123`},
		{`{"mode":"iframe"}`, 234, `"progress":234`},
		{`{"mode":"iframe"}`, 600, `"progress":0`},
	} {
		db.progress = tc.progress
		req := httptest.NewRequest("POST", "/api/videos/abcdefghijk/playback", strings.NewReader(tc.body))
		req.Header.Set("Content-Type", "application/json")
		res := mediaRequest(app, req)
		body, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != 200 || !strings.Contains(string(body), tc.want) {
			t.Fatalf("%d %s", res.StatusCode, body)
		}
	}
	if service.resolves != 0 {
		t.Fatal("manual iframe resolved native playback")
	}
	db.kind = "upcoming_stream"
	req := httptest.NewRequest("POST", "/api/videos/abcdefghijk/playback", nil)
	res := mediaRequest(app, req)
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	if !strings.Contains(string(body), "live_or_upcoming") || service.resolves != 0 {
		t.Fatalf("upcoming resolved native playback: %s", body)
	}
	db.kind = "live_stream"
	res = mediaRequest(app, httptest.NewRequest("POST", "/api/videos/abcdefghijk/playback", nil))
	defer res.Body.Close()
	body, _ = io.ReadAll(res.Body)
	if !strings.Contains(string(body), "manifest.m3u8") || service.resolves != 1 {
		t.Fatalf("live skipped native playback: %s", body)
	}
}

func TestPlaybackAudioRenditionResponse(t *testing.T) {
	app := mediaTestApp(t, &Media{service: &fakePlayback{}, db: &fakePlaybackDB{kind: "video"}}, "owner")
	req := httptest.NewRequest("POST", "/api/videos/abcdefghijk/playback", strings.NewReader(`{"audioOnly":true,"audioLanguage":"es","audioName":"Spanish"}`))
	req.Header.Set("Content-Type", "application/json")
	resp := mediaRequest(app, req)
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), `"audioTracks":[{"lang":"es","name":"Spanish"}]`) || !strings.Contains(string(body), `"selectedAudio":{"lang":"es","name":"Spanish"}`) {
		t.Fatalf("audio response: %s", body)
	}
}

func TestPlaybackRoutesRequireAuthentication(t *testing.T) {
	app := mediaTestApp(t, &Media{service: &fakePlayback{}, db: &fakePlaybackDB{}}, "")
	for _, tc := range []struct{ method, path string }{
		{"GET", "/api/playback/token/manifest.m3u8"},
		{"GET", "/api/playback/token/media/0"},
		{"HEAD", "/api/playback/token/media/0"},
		{"POST", "/api/videos/abcdefghijk/playback"},
		{"POST", "/api/videos/abcdefghijk/playback/events"},
	} {
		res := mediaRequest(app, httptest.NewRequest(tc.method, tc.path, nil))
		res.Body.Close()
		if res.StatusCode != 401 {
			t.Fatalf("%s %s: %d", tc.method, tc.path, res.StatusCode)
		}
	}
}

func TestPlaybackMediaErrorsDoNotExposeSessionOwnership(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want int
	}{
		{playback.ErrNotFound, 404}, {playback.ErrForbidden, 404},
		{playback.ErrExpired, 410}, {playback.ErrInvalidRange, 416},
		{playback.ErrBusy, 429}, {errors.New("signed upstream URL"), 502},
	} {
		service := &fakePlayback{open: func(context.Context, string, string, string, string, string) (*http.Response, error) {
			return nil, tc.err
		}}
		app := mediaTestApp(t, &Media{service: service}, "owner")
		res := mediaRequest(app, httptest.NewRequest("GET", "/api/playback/token/media/0", nil))
		body, err := io.ReadAll(res.Body)
		res.Body.Close()
		if err != nil || res.StatusCode != tc.want || string(body) != http.StatusText(tc.want) {
			t.Errorf("%v: got %d %q, want %d", tc.err, res.StatusCode, body, tc.want)
		}
	}
}

func TestPlaybackOriginAndRequestValidation(t *testing.T) {
	app := mediaTestApp(t, &Media{service: &fakePlayback{}, db: &fakePlaybackDB{}}, "owner")
	const resolve = "/api/videos/abcdefghijk/playback"
	for _, tc := range []struct {
		method, path, body, origin, site string
		want                             int
	}{
		{"GET", "/api/playback/token/manifest.m3u8", "", "https://other.test", "", 403},
		{"HEAD", "/api/playback/token/media/0", "", "", "cross-site", 403},
		{"POST", resolve, "", "null", "", 403},
		{"POST", resolve, `{"mode":"iframe"}`, "https://example.com", "", 200},
		{"POST", resolve, `{"mode":"other"}`, "", "", 400},
		{"POST", resolve, `{"audioOnly":"true"}`, "", "", 400},
		{"POST", resolve, `[1]`, "", "", 400},
		{"POST", resolve, `{`, "", "", 400},
		{"POST", resolve, strings.Repeat("x", 1025), "", "", 413},
		{"POST", resolve + "/events", strings.Repeat("x", 1025), "", "", 413},
		{"POST", resolve + "/events", `{"event":"unknown"}`, "", "", 400},
		{"POST", resolve + "/events", `{"event":"startup","seconds":1.1}`, "", "", 204},
	} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		req.Header.Set("Origin", tc.origin)
		req.Header.Set("Sec-Fetch-Site", tc.site)
		req.Header.Set("Content-Type", "application/json")
		if tc.body != "" {
			req.ContentLength = -1 // chunked bodies must have the same limit
		}
		res := mediaRequest(app, req)
		res.Body.Close()
		if res.StatusCode != tc.want || res.Header.Get("Cache-Control") != "private, no-store" {
			t.Errorf("%s %s %.40q: got %d %v, want %d and private cache headers", tc.method, tc.path, tc.body, res.StatusCode, res.Header, tc.want)
		}
	}
}

func TestPlaybackLimitsSharedByEventsAndChaptersButNotStreams(t *testing.T) {
	m := &Media{service: &fakePlayback{}, db: &fakePlaybackDB{}, cache: newChapterCache(t.Context(), nil)}
	app := mediaTestApp(t, m, "owner")
	for range 30 {
		req := httptest.NewRequest("POST", "/api/videos/abcdefghijk/playback/events", strings.NewReader(`{"event":"switch"}`))
		req.Header.Set("Content-Type", "application/json")
		res := mediaRequest(app, req)
		res.Body.Close()
		if res.StatusCode != 204 {
			t.Fatalf("event: %d", res.StatusCode)
		}
	}
	for path, want := range map[string]int{
		"/api/videos/abcdefghijk/chapters":             429,
		"/api/videos/abcdefghijk/chapters/0/thumbnail": 404,
		"/api/playback/token/manifest.m3u8":            200,
	} {
		res := mediaRequest(app, httptest.NewRequest("GET", path, nil))
		res.Body.Close()
		if res.StatusCode != want || (want == 429 && res.Header.Get("Retry-After") == "") {
			t.Fatalf("%s: got %d %v, want %d", path, res.StatusCode, res.Header, want)
		}
	}
}

func TestPlaybackPrefetchAfterSuccessfulMediaDetail(t *testing.T) {
	service := &fakePlayback{}
	db := &fakePlaybackDB{}
	m := &Media{service: service, db: db}
	route := routing.New()
	route.Middleware(web.MiddlewareFunc(m.Prefetch)).Get("/api/v1/media/{id}", func(r *web.Request) *web.Response {
		if r.URL.Query().Has("failed") {
			return web.NoContent().WithStatus(404)
		}
		return web.JSON(struct{}{})
	})
	handler, err := route.Handler()
	if err != nil {
		t.Fatal(err)
	}
	app := &web.Kernel{
		Handler:    func(r *web.Request) *web.Response { return handler(withViewer(r, "owner")) },
		Background: func(ctx context.Context, work func(context.Context)) { work(ctx) },
	}
	for _, tc := range []struct{ id, kind string }{
		{"abcdefghijk?failed", "video"}, {"bad", "video"}, {"abcdefghijk", "upcoming_stream"},
		{"abcdefghijk", "podcast_episode"}, {"lmnopqrstuv", "video"},
	} {
		db.kind = tc.kind
		res := mediaRequest(app, httptest.NewRequest("GET", "/api/v1/media/"+tc.id, nil))
		res.Body.Close()
	}
	if len(service.prefetched) != 1 || service.prefetched[0] != "owner:lmnopqrstuv" {
		t.Fatalf("unexpected prefetches: %v", service.prefetched)
	}
}

type trackedBody struct {
	io.Reader
	closed atomic.Bool
}

func (b *trackedBody) Close() error { b.closed.Store(true); return nil }

func TestNativeStreamPreservesRangesAndCloses(t *testing.T) {
	body := &trackedBody{Reader: strings.NewReader("abcd")}
	var requestContext context.Context
	service := &fakePlayback{open: func(ctx context.Context, user, session, resource, method, byteRange string) (*http.Response, error) {
		requestContext = ctx
		if user != "owner" || session != "token" || resource != "s42?t=opaque_1" || byteRange != "bytes=4-7" {
			t.Errorf("incorrect forwarding")
		}
		return &http.Response{StatusCode: 206, ContentLength: 4, Header: http.Header{"Content-Type": {"video/mp4"}, "Content-Range": {"bytes 4-7/10"}, "Accept-Ranges": {"bytes"}}, Body: body}, nil
	}}
	app := mediaTestApp(t, &Media{service: service}, "owner")
	req := httptest.NewRequest("GET", "/api/playback/token/media/s42?t=opaque_1", nil)
	req.Header.Set("Range", "bytes=4-7")
	res := mediaRequest(app, req)
	defer res.Body.Close()
	data, _ := io.ReadAll(res.Body)
	if res.StatusCode != 206 || string(data) != "abcd" || res.ContentLength != 4 || res.Header.Get("Content-Range") != "bytes 4-7/10" || res.Header.Get("Content-Type") != "video/mp4" {
		t.Fatalf("bad stream: %+v %s", res, data)
	}
	if !body.closed.Load() || !errors.Is(requestContext.Err(), context.Canceled) {
		t.Fatal("upstream not closed and canceled")
	}
}

func TestNativeStreamHEADPreservesLengthAndReleasesWithoutRead(t *testing.T) {
	body := &trackedBody{}
	service := &fakePlayback{open: func(_ context.Context, _, _, _, method, byteRange string) (*http.Response, error) {
		if method != "HEAD" || byteRange != "bytes=0-7" {
			t.Errorf("unexpected upstream %s %s", method, byteRange)
		}
		return &http.Response{StatusCode: 206, ContentLength: 8, Header: http.Header{"Content-Range": {"bytes 0-7/12"}}, Body: body}, nil
	}}
	app := mediaTestApp(t, &Media{service: service}, "owner")
	req := httptest.NewRequest("HEAD", "/api/playback/token/media/0", nil)
	req.Header.Set("Range", "bytes=0-7")
	res := mediaRequest(app, req)
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	if err != nil || res.StatusCode != 206 || res.ContentLength != 8 || len(data) != 0 || !body.closed.Load() {
		t.Fatalf("HEAD response: %+v, %q, %v, closed=%t", res, data, err, body.closed.Load())
	}
}

// Real sockets exercise the kernel's streaming path; a recorder buffers its result.
// The producer is effectively unbounded, so a buffering adapter would hang.
func TestNativeStreamDisconnectCancelsWithoutBuffering(t *testing.T) {
	upstreamCanceled := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(upstreamCanceled)
		chunk := strings.Repeat("x", 32768)
		for {
			select {
			case <-r.Context().Done():
				return
			default:
			}
			if _, err := io.WriteString(w, chunk); err != nil {
				return
			}
			w.(http.Flusher).Flush()
		}
	}))
	defer upstream.Close()
	service := &fakePlayback{open: func(ctx context.Context, _, _, _, _, _ string) (*http.Response, error) {
		req, _ := http.NewRequestWithContext(ctx, "GET", upstream.URL, nil)
		return upstream.Client().Do(req)
	}}
	app := httptest.NewServer(mediaTestApp(t, &Media{service: service}, "owner"))
	defer app.Close()
	client := app.Client()
	client.Timeout = 3 * time.Second
	res, err := client.Get(app.URL + "/api/playback/token/media/0")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = io.ReadFull(res.Body, make([]byte, 1024)); err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	select {
	case <-upstreamCanceled:
	case <-time.After(3 * time.Second):
		t.Fatal("upstream did not stop after downstream disconnect")
	}
}

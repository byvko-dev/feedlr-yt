package server

import (
	"context"
	"errors"
	"io"
	"maps"
	"math"
	"mime"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cufee/feedlr-yt/internal/api/youtube"
	"github.com/cufee/feedlr-yt/internal/database"
	"github.com/cufee/feedlr-yt/internal/metrics"
	"github.com/cufee/feedlr-yt/internal/netproxy"
	"github.com/cufee/feedlr-yt/internal/playback"
	"github.com/rs/zerolog/log"
	"go.laravel.com/routing"
	"go.laravel.com/web"
)

type playbackBackend interface {
	Resolve(context.Context, string, string) playback.Result
	ResolveAudioTrack(context.Context, string, string, playback.AudioTrack) playback.Result
	Manifest(string, string) ([]byte, error)
	Prefetch(string, string)
	OpenMedia(context.Context, string, string, string, string, string) (*http.Response, error)
	Available() bool
	Close()
}

type Media struct {
	db              database.Client
	recorder        *metrics.Recorder
	service         playbackBackend
	cache           *chapterCache
	thumbnailClient chapterThumbnailClient
	http            *http.Client
	cancel          context.CancelFunc
}

func NewMedia(db database.Client, yt *youtube.Client, recorder *metrics.Recorder, pool *netproxy.ProxyPool) *Media {
	cfg := playback.Config{ForceIframe: strings.EqualFold(os.Getenv("NATIVE_PLAYBACK_ENABLED"), "false"), Observe: recorder.ObservePlayback, Store: db}
	service, err := playback.New(cfg)
	if err != nil {
		// Invalid optional playback configuration must not prevent iframe playback.
		log.Warn().Msg("Native playback configuration invalid; using YouTube player")
		service, _ = playback.New(playback.Config{ForceIframe: true, Observe: recorder.ObservePlayback})
	}
	ctx, cancel := context.WithCancel(context.Background())
	m := &Media{
		db: db, recorder: recorder, service: service, cache: newChapterCache(ctx, yt), cancel: cancel,
		http: &http.Client{
			Transport: pool.NewSharedTransport(),
			Timeout:   10 * time.Second,
		},
	}
	if yt != nil {
		m.thumbnailClient = yt
	}
	return m
}

func (m *Media) Warm() { m.service.Available() }

func (m *Media) Close() {
	m.cancel()
	m.service.Close()
	m.http.CloseIdleConnections()
}

func (m *Media) Register(route *routing.Router) {
	route.Get("/thumb/video/{id}/{variant}", m.videoThumbnail)
	route.Get("/thumb/channel/{id}", m.channelThumbnail)
	route.Get("/media/stream/{id}", m.stream)

	private := route.Middleware(web.MiddlewareFunc(playbackAuthentication))
	requests := playbackLimit(30)
	private.Get("/api/videos/{id}/chapters", m.chapters).Middleware(requests)
	thumbnails := private.Middleware(playbackLimit(120))
	thumbnails.Get("/api/videos/{id}/history-thumbnail", m.historyThumbnail)
	thumbnails.Get("/api/videos/{id}/chapters/{index}/thumbnail", m.thumbnail)
	thumbnails.Get("/api/videos/{id}/storyboards/{index}/thumbnail", m.storyboardThumbnail)

	origin := private.Middleware(web.MiddlewareFunc(playbackSameOrigin))
	posts := origin.Middleware(requests, web.MiddlewareFunc(playbackBody))
	posts.Post("/api/videos/{id}/playback", m.resolve)
	posts.Post("/api/videos/{id}/playback/events", m.event)
	// Segments bypass the general API limit. The service bounds concurrency
	// and owns the two-minute timeout for the whole stream, including HEAD.
	origin.Get("/api/playback/{session}/manifest.m3u8", m.manifest)
	origin.Get("/api/playback/{session}/media/{resource}", m.media).Timeout(0)
}

// Prefetch wraps the versioned API, which owns the media detail route.
// Start extraction only after that route has served an authenticated viewer.
func (m *Media) Prefetch(r *web.Request, next web.Next) *web.Response {
	res := next(r)
	if r.Method != http.MethodGet || r.Route().URI != "/api/v1/media/{id}" || res.Status != http.StatusOK {
		return res
	}
	id, user := r.PathValue("id"), viewer(r)
	if user == "" || !playback.ValidVideoID(id) {
		return res
	}
	r.Background(func(ctx context.Context) error {
		ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		video, err := m.db.GetVideoByID(ctx, id)
		if err != nil || video == nil {
			return nil
		}
		switch youtube.VideoType(video.Type) {
		case youtube.VideoTypeUpcomingStream, youtube.VideoTypePodcastEpisode:
			return nil
		}
		m.service.Prefetch(user, id)
		return nil
	})
	return res
}

func mediaStatus(status int) *web.Response {
	return web.Text(http.StatusText(status)).WithStatus(status)
}

func playbackAuthentication(r *web.Request, next web.Next) *web.Response {
	if viewer(r) == "" {
		return mediaStatus(http.StatusUnauthorized)
	}
	res := next(r)
	if res.Header.Get("Cache-Control") == "" {
		res.Header.Set("Cache-Control", "private, no-store")
	}
	return res
}

func playbackSameOrigin(r *web.Request, next web.Next) *web.Response {
	if r.Header.Get("Sec-Fetch-Site") == "cross-site" {
		return mediaStatus(http.StatusForbidden)
	}
	if origin := r.Header.Get("Origin"); origin != "" {
		parsed, err := url.Parse(origin)
		if err != nil || parsed.Host != r.Host || (parsed.Scheme != "http" && parsed.Scheme != "https") {
			return mediaStatus(http.StatusForbidden)
		}
	}
	return next(r)
}

// Preserve the per-viewer fixed minute window, not a replenishing token bucket.
func playbackLimit(limit int) web.MiddlewareFunc {
	type window struct {
		count int
		reset int64
	}
	var mu sync.Mutex
	var sweep int64
	windows := make(map[string]window)
	return func(r *web.Request, next web.Next) *web.Response {
		user := viewer(r)
		mu.Lock()
		now := time.Now().Unix()
		if now >= sweep {
			maps.DeleteFunc(windows, func(_ string, w window) bool { return w.reset <= now })
			sweep = now + 60
		}
		w := windows[user]
		if w.reset <= now {
			w = window{reset: now + 60}
		}
		w.count++
		windows[user] = w
		mu.Unlock()
		reset := strconv.FormatInt(w.reset-now, 10)
		if w.count > limit {
			return mediaStatus(http.StatusTooManyRequests).WithHeader("Retry-After", reset)
		}
		return next(r).WithHeader("X-RateLimit-Limit", strconv.Itoa(limit)).
			WithHeader("X-RateLimit-Remaining", strconv.Itoa(limit-w.count)).
			WithHeader("X-RateLimit-Reset", reset)
	}
}

// Check even chunked and unknown content types before the router parses input.
func playbackBody(r *web.Request, next web.Next) *web.Response {
	body, err := r.PeekBody(1025)
	if len(body) > 1024 {
		return mediaStatus(http.StatusRequestEntityTooLarge)
	}
	if err != nil || r.ParseInput() != nil {
		return mediaStatus(http.StatusBadRequest)
	}
	if len(body) > 0 && !r.IsJSON() {
		kind, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if kind != "application/x-www-form-urlencoded" && kind != "multipart/form-data" {
			return mediaStatus(http.StatusBadRequest)
		}
	}
	return next(r)
}

func bindPlayback(r *web.Request, dst any) error {
	// Unlike form binding, JSON must not coerce strings into booleans or
	// accept a top-level array as an empty set of fields.
	if r.IsJSON() && r.ContentLength != 0 {
		return r.JSONInto(dst)
	}
	return r.BindInto(dst)
}

func (m *Media) resolve(r *web.Request) *web.Response {
	id := r.PathValue("id")
	if !playback.ValidVideoID(id) {
		return mediaStatus(http.StatusBadRequest)
	}
	var request struct {
		Mode          string `json:"mode"`
		AudioOnly     bool   `json:"audioOnly"`
		AudioLanguage string `json:"audioLanguage"`
		AudioName     string `json:"audioName"`
	}
	if bindPlayback(r, &request) != nil || (request.Mode != "" && request.Mode != "native" && request.Mode != "iframe") {
		return mediaStatus(http.StatusBadRequest)
	}
	ctx, cancel := context.WithTimeout(r.Context(), playback.ResolveTimeout+2*time.Second)
	defer cancel()
	user := viewer(r)
	result := playback.Result{Mode: "iframe", Reason: "manual"}
	progress := int64(0)
	views, err := m.db.GetUserViews(ctx, user, id)
	if err != nil {
		return web.JSON(map[string]string{"error": "progress_unavailable"}).WithStatus(http.StatusServiceUnavailable)
	}
	for _, view := range views {
		if view.VideoID == id {
			progress = max(0, view.Progress)
			break
		}
	}
	video, err := m.db.GetVideoByID(ctx, id)
	if err != nil || video == nil {
		return web.JSON(map[string]string{"error": "video_unavailable"}).WithStatus(http.StatusServiceUnavailable)
	}
	if video.Duration > 0 && progress >= video.Duration {
		progress = 0
	}
	if request.Mode != "iframe" {
		switch youtube.VideoType(video.Type) {
		case youtube.VideoTypeUpcomingStream:
			result.Reason = "live_or_upcoming"
		case youtube.VideoTypePodcastEpisode:
			return mediaStatus(http.StatusBadRequest)
		default:
			if request.AudioOnly {
				result = m.service.ResolveAudioTrack(ctx, user, id, playback.AudioTrack{Language: request.AudioLanguage, Name: request.AudioName})
			} else {
				result = m.service.Resolve(ctx, user, id)
			}
		}
	}
	m.recorder.ObservePlayback("selection", result.Reason)
	payload := map[string]any{"mode": result.Mode, "reason": result.Reason, "progress": progress, "manifestUrl": result.ManifestURL, "expiresAt": result.ExpiresAt, "audioOnly": result.AudioOnly, "qualities": result.Qualities, "isLive": result.IsLive}
	if result.Qualities == nil {
		payload["qualities"] = nil
	}
	if result.AudioOnly {
		payload["audioTracks"] = result.AudioTracks
		payload["selectedAudio"] = result.SelectedAudio
	}
	return web.JSON(payload)
}

func (m *Media) manifest(r *web.Request) *web.Response {
	manifest, err := m.service.Manifest(viewer(r), r.PathValue("session"))
	if err != nil {
		return playbackError(err)
	}
	return &web.Response{Status: http.StatusOK, Header: http.Header{"Content-Type": {playback.HLSContentType}}, Body: manifest}
}

func (m *Media) media(r *web.Request) *web.Response {
	resource := r.PathValue("resource")
	if token := r.URL.Query().Get("t"); token != "" {
		resource += "?t=" + token
	}
	response, err := m.service.OpenMedia(r.Context(), viewer(r), r.PathValue("session"), resource, r.Method, r.Header.Get("Range"))
	if err != nil {
		switch {
		case errors.Is(err, playback.ErrExpired):
			m.recorder.ObservePlayback("media", "expired_session")
		case errors.Is(err, playback.ErrNotFound), errors.Is(err, playback.ErrForbidden):
			m.recorder.ObservePlayback("media", "missing_session")
		case errors.Is(err, playback.ErrBusy):
			m.recorder.ObservePlayback("media", "busy")
		case errors.Is(err, playback.ErrInvalidRange):
			m.recorder.ObservePlayback("media", "invalid_range")
		}
		return playbackError(err)
	}
	// Laravel skips the producer for HEAD and bodyless statuses. Always release
	// the upstream stream and its concurrency slot, even on disconnect.
	r.AfterResponse(func() { response.Body.Close() })
	res := web.Stream(func(w io.Writer) error {
		_, err := io.Copy(w, response.Body)
		return err
	}).WithStatus(response.StatusCode)
	for _, name := range []string{"Content-Type", "Content-Range", "Accept-Ranges", "ETag", "Last-Modified"} {
		if value := response.Header.Get(name); value != "" {
			res.Header.Set(name, value)
		}
	}
	res.Header.Set("X-Content-Type-Options", "nosniff")
	if response.ContentLength >= 0 {
		res.Header.Set("Content-Length", strconv.FormatInt(response.ContentLength, 10))
	}
	return res
}

func playbackError(err error) *web.Response {
	switch {
	case errors.Is(err, playback.ErrNotFound), errors.Is(err, playback.ErrForbidden):
		return mediaStatus(http.StatusNotFound)
	case errors.Is(err, playback.ErrExpired):
		return mediaStatus(http.StatusGone)
	case errors.Is(err, playback.ErrBusy):
		return mediaStatus(http.StatusTooManyRequests)
	case errors.Is(err, playback.ErrInvalidRange):
		return mediaStatus(http.StatusRequestedRangeNotSatisfiable)
	default:
		return mediaStatus(http.StatusBadGateway)
	}
}

func (m *Media) event(r *web.Request) *web.Response {
	var event struct {
		Event   string  `json:"event"`
		Reason  string  `json:"reason"`
		Seconds float64 `json:"seconds"`
	}
	if bindPlayback(r, &event) != nil {
		return mediaStatus(http.StatusBadRequest)
	}
	switch event.Event {
	case "startup", "fallback", "media_error", "renewal", "switch":
	default:
		return mediaStatus(http.StatusBadRequest)
	}
	switch event.Reason {
	case "native", "iframe", "manual", "startup_timeout", "playback_stall",
		"expired_media", "unsupported_browser", "unsupported_codec", "native_error",
		"iframe_failed", "scheduled", "resolution_failed", "invalid_resolution",
		"server_fallback", "ready", "live_or_upcoming", "disabled", "unconfigured",
		"invalid_video", "busy", "resolution_timeout", "health_unavailable",
		"expired_urls", "video_unavailable", "invalid_manifest", "internal_error":
	default:
		event.Reason = "other"
	}
	m.recorder.ObservePlayback(event.Event, event.Reason)
	if event.Event == "startup" && !math.IsNaN(event.Seconds) && !math.IsInf(event.Seconds, 0) && event.Seconds >= 0 && event.Seconds <= 600 {
		m.recorder.ObservePlaybackStartup(event.Seconds)
	}
	return web.NoContent()
}

// Package webapi serves the versioned JSON contract shared by Feedlr's clients.
package webapi

import (
	"context"
	"encoding/json"
	"errors"
	"mime"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/cufee/feedlr-yt/internal/api/podcastindex"
	"github.com/cufee/feedlr-yt/internal/api/youtube"
	"github.com/cufee/feedlr-yt/internal/database"
	"github.com/cufee/feedlr-yt/internal/logic"
	"github.com/cufee/feedlr-yt/internal/sessions"
	"github.com/go-webauthn/webauthn/webauthn"
	"go.laravel.com/auth"
	"go.laravel.com/httpclient"
	"go.laravel.com/rate"
	"go.laravel.com/routing"
	"go.laravel.com/web"
	"golang.org/x/sync/singleflight"
)

type API struct {
	db                 database.Client
	library            *logic.Library
	sessions           *sessions.SessionClient
	wa                 *webauthn.WebAuthn
	index              *podcastindex.Client
	sync               *logic.YouTubeSyncService
	tv                 *logic.YouTubeTVSyncService
	documents          *httpclient.Client
	fetchVideoMetadata func(context.Context, string) (*youtube.VideoDetails, error)
	mediaRefresh       singleflight.Group
	refreshSlots       chan struct{}
}

func New(library *logic.Library, sc *sessions.SessionClient, wa *webauthn.WebAuthn, index *podcastindex.Client, sync *logic.YouTubeSyncService, tv *logic.YouTubeTVSyncService) *API {
	return &API{db: library.DB, library: library, sessions: sc, wa: wa, index: index, sync: sync, tv: tv,
		documents: httpclient.CheckRedirect(legalRedirect).Timeout(8 * time.Second), refreshSlots: make(chan struct{}, 4)}
}

func (a *API) Register(route *routing.Router) {
	root := route.Middleware(web.MiddlewareFunc(sameOrigin))
	callbacks := root.Middleware(auth.Authenticate{})
	callbacks.Get("/auth/youtube/callback", handle(a.youtubeCallback))
	callbacks.Get("/api/settings/youtube-sync/connect/callback", handle(a.youtubeCallback))
	public := root.Prefix("/api/v1").Limits(web.Limits{Body: 32768}).Middleware(web.MiddlewareFunc(throttle))
	public.Get("/session", handle(a.session))
	public.Get("/legal/{document}", handle(a.legal))
	public.Post("/logout", handle(a.logout))
	public.Post("/auth/login/begin", handle(a.loginBegin))
	public.Post("/auth/login/finish", handle(a.loginFinish))
	public.Post("/auth/register/begin", handle(a.registerBegin))
	public.Post("/auth/register/finish", handle(a.registerFinish))
	public.Get("/media/{id}", handle(a.media))
	public.Get("/channels/{id}", handle(a.channel))

	user := public.Middleware(auth.Authenticate{})
	user.Post("/passkeys/add/begin", handle(a.passkeyBegin))
	user.Post("/passkeys/add/finish", handle(a.passkeyFinish))
	user.Delete("/passkeys/{id}", handle(a.deletePasskey))
	user.Get("/feed", handle(a.feed))
	user.Get("/history", handle(a.history))
	user.Get("/watch-later", handle(a.watchLater))
	user.Put("/watch-later/{id}", handle(a.setWatchLater))
	user.Get("/tv/status", handle(a.tvPlayerStatus))
	user.Post("/media/{id}/tv", handle(a.sendToTV))
	user.Get("/media/{id}/segments", handle(a.podcastSegments))
	user.Post("/media/{id}/segments", handle(a.startPodcastSegments))
	user.Patch("/media/{id}/state", handle(a.patchMedia))
	user.Get("/subscriptions", handle(a.subscriptions))
	user.Post("/subscriptions", handle(a.subscribe))
	user.Delete("/subscriptions/{id}", handle(a.unsubscribe))
	user.Patch("/subscriptions/{id}", handle(a.subscriptionFilter))
	user.Get("/search", handle(a.search))
	user.Post("/podcasts/open", handle(a.openPodcast))
	// Leave room for middleware and the handler's error response outside its one-minute budget.
	const providerRouteTimeout = time.Minute + 5*time.Second
	user.Post("/channels/{id}/refresh", handle(a.refreshChannel)).Timeout(providerRouteTimeout)
	user.Get("/playlists", handle(a.playlists))
	user.Post("/playlists", handle(a.createPlaylist))
	user.Post("/playlists/import", handle(a.importPlaylist)).Timeout(providerRouteTimeout)
	user.Get("/playlists/{id}", handle(a.playlist))
	user.Patch("/playlists/{id}", handle(a.updatePlaylist))
	user.Delete("/playlists/{id}", handle(a.deletePlaylist))
	user.Post("/playlists/{id}/sync", handle(a.syncPlaylist)).Timeout(providerRouteTimeout)
	user.Post("/playlists/{id}/items", handle(a.addPlaylistItem))
	user.Put("/playlists/{id}/items/{mediaId}", handle(a.setPlaylistItem))
	user.Post("/playlists/{id}/items/{mediaId}/move", handle(a.movePlaylistItem))
	user.Get("/settings", handle(a.settings))
	user.Patch("/settings", handle(a.patchSettings))
	user.Post("/settings/youtube/connect", handle(a.connectYouTube))
	user.Post("/settings/youtube/disconnect", handle(a.disconnectYouTube))
	user.Put("/settings/youtube", handle(a.enableYouTube))
	user.Post("/settings/tv/connect", handle(a.connectTV))
	user.Delete("/settings/tv", handle(a.disconnectTV))
	user.Put("/settings/tv", handle(a.enableTV))
}

func handle(fn func(*web.Request) (*web.Response, error)) web.Handler {
	return func(r *web.Request) *web.Response {
		res, err := fn(r)
		if err != nil {
			return web.Fail(err)
		}
		return res
	}
}

func currentSession(r *web.Request) sessions.Session {
	if v := auth.User[sessions.Viewer](r); v != nil {
		return v.Session
	}
	return sessions.Session{}
}

func viewer(r *web.Request) string {
	return auth.ID(r)
}

func (a *API) Identify(r *web.Request) (*sessions.Viewer, error) {
	if r.Is("assets/*", "ui-assets/*", "favicon.png", "thumb/*", "media/stream/*") {
		return nil, nil
	}
	if cookie, err := r.Cookie("session_id"); err == nil && a.sessions != nil {
		ctx := r.Context()
		if r.Is("api/playback/*", "api/videos/*") {
			// Bound only the session lookup, not the stream that follows it.
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
		}
		if s, err := a.sessions.GetReadOnly(ctx, cookie.Value); err == nil && s.Valid() {
			id, _ := s.UserID()
			return &sessions.Viewer{ID: id, Session: s}, nil
		}
	}
	return nil, nil
}

func sameOrigin(r *web.Request, next web.Next) *web.Response {
	if r.Method != "GET" && r.Method != "HEAD" && r.Method != "OPTIONS" {
		origin := r.Header.Get("Origin")
		u, err := url.Parse(origin)
		if r.Header.Get("Sec-Fetch-Site") == "cross-site" || origin != "" && (err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host != r.Host) {
			return web.Fail(fail(403, "origin_forbidden", "Use this application's origin"))
		}
	}
	return next(r).WithHeader("Cache-Control", "private, no-store")
}

func throttle(r *web.Request, next web.Next) *web.Response {
	key := "ip:" + r.IP()
	if id := viewer(r); id != "" {
		key = "user:" + id
	}
	if _, err := rate.Attempt(r, key, rate.PerMinute(300)); err != nil {
		return web.Fail(err)
	}
	return next(r)
}

type apiError struct {
	status        int
	code, message string
	fields        map[string]string
}

func (e *apiError) Error() string   { return e.message }
func (e *apiError) StatusCode() int { return e.status }
func fail(status int, code, message string) error {
	return &apiError{status: status, code: code, message: message}
}
func invalid(field, message string) error {
	return &apiError{status: 422, code: "validation", message: "Check the submitted values", fields: map[string]string{field: message}}
}

// RenderError also handles failures before dispatch, including Laravel's JSON parser.
func RenderError(r *web.Request, err error) *web.Response {
	if !strings.HasPrefix(r.URL.Path, "/api/") && r.URL.Path != "/auth/youtube/callback" {
		return nil
	}
	var problem *apiError
	if !errors.As(err, &problem) {
		switch {
		case errors.Is(err, auth.ErrUnauthenticated):
			problem = &apiError{401, "unauthenticated", "Please sign in to continue", nil}
		case database.IsErrNotFound(err):
			problem = &apiError{404, "not_found", "This item is unavailable", nil}
		case web.StatusOf(err) == 400:
			problem = &apiError{400, "invalid_json", "The JSON request is invalid", nil}
		case web.StatusOf(err) == 408:
			problem = &apiError{408, "request_timeout", "The request timed out. Please try again.", nil}
		case web.StatusOf(err) == 413:
			problem = &apiError{413, "body_too_large", "The request is too large", nil}
		case web.StatusOf(err) == 429:
			problem = &apiError{429, "rate_limited", "Please wait before trying again", nil}
		case web.StatusOf(err) == 503:
			problem = &apiError{503, "service_unavailable", "The service is temporarily unavailable. Please try again.", nil}
		case web.StatusOf(err) == 404 || web.StatusOf(err) == 405:
			problem = &apiError{404, "not_found", "This API endpoint does not exist", nil}
		default:
			problem = &apiError{500, "internal_error", "The request could not be completed. Please try again.", nil}
		}
	}
	res := web.JSON(Error{Error: Problem{Code: problem.code, Message: problem.message, Fields: problem.fields}}).WithStatus(problem.status).WithHeader("Cache-Control", "private, no-store")
	if problem.status == 429 {
		res.WithHeader("Retry-After", "60")
	}
	return res
}

func body(r *web.Request, out any) error {
	kind, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || kind != "application/json" {
		return fail(415, "json_required", "Send an application/json request")
	}
	// Laravel validates the complete document. The v1 contract also rejects unknown fields.
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if err := d.Decode(out); err != nil {
		return fail(400, "invalid_json", "The JSON request is invalid")
	}
	return nil
}

func pagination(r *web.Request) (int, int, error) {
	q := r.URL.Query()
	limit, offset := 24, 0
	var err error
	if q.Get("limit") != "" {
		limit, err = strconv.Atoi(q.Get("limit"))
	}
	if err != nil || limit < 1 || limit > 100 {
		return 0, 0, invalid("limit", "Use a number from 1 to 100")
	}
	if q.Get("offset") != "" {
		offset, err = strconv.Atoi(q.Get("offset"))
	}
	if err != nil || offset < 0 || offset > 1000000 {
		return 0, 0, invalid("offset", "Use a nonnegative page offset")
	}
	return limit, offset, nil
}

package webapi

import (
	"context"
	"crypto/subtle"
	"net/http"
	"time"

	"go.laravel.com/web"
)

func (a *API) youtubeCallback(r *web.Request) (*web.Response, error) {
	service := a.sync
	if service == nil {
		return nil, fail(503, "youtube_sync_unavailable", "YouTube synchronization is not configured")
	}
	// Consume the state cookie even when the provider or the state check fails.
	expired := &http.Cookie{
		Name: "youtube_sync_state", Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode,
		Expires: time.Unix(1, 0), MaxAge: -1,
	}
	reject := func(status int, code, message string) (*web.Response, error) {
		return web.Fail(fail(status, code, message)).WithCookie(expired), nil
	}
	userID := viewer(r)
	state := r.CookieValue("youtube_sync_state")
	query := r.URL.Query()
	expected := state + ":" + userID
	if state == "" || subtle.ConstantTimeCompare([]byte(query.Get("state")), []byte(expected)) != 1 {
		return reject(400, "invalid_oauth_state", "The YouTube connection request expired. Start again.")
	}
	if query.Get("error") != "" {
		return reject(400, "oauth_cancelled", "The YouTube connection was canceled")
	}
	code := query.Get("code")
	if code == "" {
		return reject(400, "oauth_code_missing", "YouTube did not provide an authorization code")
	}
	if err := service.CompleteOAuth(r, userID, code); err != nil {
		return reject(502, "oauth_failed", "YouTube could not be connected. Please try again.")
	}
	r.Background(func(ctx context.Context) error {
		ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		return service.RunSyncForUser(ctx, userID)
	})
	return web.Redirect("/app/settings/youtube").WithStatus(http.StatusSeeOther).WithCookie(expired), nil
}

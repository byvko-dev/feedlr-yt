package server

import (
	"cmp"
	"net/http"
	"os"

	"go.laravel.com/web"
)

func (u *Frontend) Middleware(r *web.Request, next web.Next) *web.Response {
	if r.Is("ui-assets", "ui-assets/*", "assets/*", "favicon.png") {
		return next(r)
	}
	if os.Getenv("MAINTENANCE_MODE") == "true" {
		if r.Is("api/*") {
			return frontendError(http.StatusServiceUnavailable, "maintenance", "Feedlr is taking a short break. Please try again soon.").
				WithHeader("Retry-After", "60").WithHeader("Cache-Control", "no-store")
		}
		return renderFrontend(frontendDocument{Title: "Feedlr · Back soon", Description: "Feedlr is taking a short break for maintenance.", Styles: u.styles, Maintenance: true}).
			WithStatus(http.StatusServiceUnavailable).WithHeader("Retry-After", "60")
	}

	res := next(r)
	// Keep explicit cache policies (notably documents, thumbnails and media).
	if res.Header.Get("Cache-Control") == "" {
		res.WithHeader("Cache-Control", "no-cache, no-store, must-revalidate")
	}
	return res
}

func (u *Frontend) RequestMetrics(r *web.Request, next web.Next) *web.Response {
	res := next(r)
	u.library.Metrics.IncHTTPRequest(r.Method, r.Route().URI, cmp.Or(res.Status, http.StatusOK))
	return res
}

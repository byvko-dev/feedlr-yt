package server

import (
	"github.com/cufee/feedlr-yt/internal/server/webapi"
	laravel "go.laravel.com"
	"go.laravel.com/auth"
	"go.laravel.com/config"
	"go.laravel.com/routing"
	"go.laravel.com/web"
)

func Routes(ui *Frontend, api *webapi.API, media *Media, identify web.Middleware) laravel.Routes {
	// Feedlr's session_id is shared with existing clients. Bare avoids Laravel's
	// separate encrypted browser session and CSRF token protocol.
	return laravel.Routes{Health: "/healthy", Bare: func(route *routing.Router, _ *config.Config) {
		root := route.Middleware(web.MiddlewareFunc(ui.RequestMetrics), web.MiddlewareFunc(ui.Middleware), identify)
		api.Register(root.Middleware(web.MiddlewareFunc(media.Prefetch)))
		media.Register(root)
		ui.Register(root)
	}}
}

func viewer(r *web.Request) string { return auth.ID(r) }

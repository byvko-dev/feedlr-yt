package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/cufee/feedlr-yt/internal/server/webapi"
	laravel "go.laravel.com"
	"go.laravel.com/auth"
	"go.laravel.com/config"
	"go.laravel.com/laraveltest"
	"go.laravel.com/routing"
	"go.laravel.com/web"
)

func TestSPADocumentNavigationAndJSONBoundary(t *testing.T) {
	t.Setenv("FEEDLR_VITE_URL", "")
	t.Setenv("MAINTENANCE_MODE", "")
	assets := frontendFixture()
	assets["assets/favicon.png"] = &fstest.MapFile{Data: []byte("icon")}
	frontend := testFrontend(t, assets, nil)
	api := webapi.New(frontend.library, nil, nil, nil, nil, nil)
	app := laraveltest.New(t, laravel.Options{
		Env:    config.NewEnv(map[string]string{"APP_ENV": "testing"}),
		Errors: web.Errors{Render: webapi.RenderError},
		Routes: laravel.Routes{Bare: func(route *routing.Router, _ *config.Config) {
			root := route.Middleware(web.MiddlewareFunc(frontend.RequestMetrics), web.MiddlewareFunc(frontend.Middleware))
			api.Register(root.Middleware(auth.Via(api.Identify).Optional()))
			frontend.Register(root)
		}},
	}).WithoutRedirects()
	for _, path := range []string{
		"/", "/error", "/429", "/legal/privacy-policy", "/legal/terms-of-service", "/login?return=%2Fapp",
		"/channel/creator", "/video/abcdefghijk", "/app", "/app/recent?source=podcasts&page=2",
		"/app/watch-later?page=2", "/app/playlist/collection", "/app/settings", "/app/settings/podcasts",
		"/app/onboarding", "/app/subscriptions", "/app/playlists",
	} {
		app.Get(path).AssertOK().AssertHeaderContains("Content-Type", "text/html").AssertSeeHTML(`id="root"`).
			AssertHeaderMissing("Location").AssertHeader("Cache-Control", "no-store")
	}
	app.Get("/missing-page").AssertNotFound().AssertSeeHTML(`id="root"`).AssertHeader("Cache-Control", "no-store")
	app.Head("/missing-page").AssertNotFound().AssertHeaderContains("Content-Type", "text/html")
	for _, item := range []struct {
		method, path string
		status       int
	}{
		{"GET", "/api/v1/session", 200},
		{"GET", "/api/v1/feed", 401},
		{"GET", "/api/retired", 404},
		{"POST", "/api/playlists", 404},
		{"POST", "/api/videos/abcdefghijk/watch-later", 404},
		{"POST", "/login/begin", 405},
	} {
		app.Do(httptest.NewRequest(item.method, item.path, nil)).AssertStatus(item.status).
			AssertHeaderContains("Content-Type", "application/json").AssertHeaderMissing("Location").
			AssertHeaderMissing("HX-Redirect").AssertHeaderContains("Cache-Control", "no-store")
	}
	app.Get("/api/retired").AssertJSONPath("error.code", "not_found")
	app.Post("/login", nil).AssertMethodNotAllowed().AssertJSONPath("error.code", "method_not_allowed")
	t.Setenv("MAINTENANCE_MODE", "true")
	app.Get("/api/v1/session").AssertServiceUnavailable().AssertJSONPath("error.code", "maintenance")
}

func TestSPAAssetCachePolicyAcrossDeployments(t *testing.T) {
	t.Setenv("FEEDLR_VITE_URL", "")
	t.Setenv("MAINTENANCE_MODE", "")
	for _, build := range []struct{ name, current, absent string }{
		{"previous", "123", "789"},
		{"next", "789", "123"},
	} {
		t.Run(build.name, func(t *testing.T) {
			assets := frontendFixture()
			if build.current != "123" {
				assets["assets/ui/manifest.json"].Data = []byte(strings.ReplaceAll(string(assets["assets/ui/manifest.json"].Data), "app-123", "app-"+build.current))
				for _, ext := range []string{"js", "css"} {
					assets["assets/ui/assets/app-"+build.current+"."+ext] = assets["assets/ui/assets/app-123."+ext]
					delete(assets, "assets/ui/assets/app-123."+ext)
				}
			}
			assets["assets/favicon.png"] = &fstest.MapFile{Data: []byte("icon")}
			app := frontendClient(t, testFrontend(t, assets, nil))
			app.Get("/app").AssertOK().AssertHeader("Cache-Control", "no-store").
				AssertSee("/ui-assets/assets/app-" + build.current + ".js").AssertDontSee("/ui-assets/assets/app-" + build.absent + ".js")
			for _, method := range []string{http.MethodGet, http.MethodHead} {
				for _, item := range []struct {
					path, policy string
					status       int
				}{
					{"assets/app-" + build.current + ".js", "public, max-age=31536000, immutable", http.StatusOK},
					{"assets/app-" + build.current + ".css", "public, max-age=31536000, immutable", http.StatusOK},
					{"assets/app-" + build.absent + ".js", "no-store", http.StatusNotFound},
					{"assets/app-" + build.absent + ".css", "no-store", http.StatusNotFound},
					{".private.js", "no-store", http.StatusNotFound},
					{"manifest.json", "no-cache", http.StatusOK},
				} {
					response := app.Do(httptest.NewRequest(method, "/ui-assets/"+item.path, nil)).AssertStatus(item.status).AssertHeaderMissing("Location")
					if strings.Contains(response.Header.Get("Content-Type"), "text/html") {
						t.Fatalf("%s %s: unexpected HTML response", method, item.path)
					}
					assertFrontendAssetCachePolicy(t, response, item.policy)
				}
			}
			for _, method := range []string{http.MethodPost, http.MethodOptions} {
				response := app.Do(httptest.NewRequest(method, "/ui-assets/assets/app-"+build.current+".js", nil)).
					AssertMethodNotAllowed().AssertHeader("Allow", "GET, HEAD")
				assertFrontendAssetCachePolicy(t, response, "no-store")
			}
		})
	}
}

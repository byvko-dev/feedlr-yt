package server

import (
	"context"
	"database/sql"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"testing/fstest"
	"time"

	"github.com/aarondl/null/v9"
	"github.com/cufee/feedlr-yt/internal/database"
	"github.com/cufee/feedlr-yt/internal/database/models"
	"github.com/cufee/feedlr-yt/internal/logic"
	"github.com/cufee/feedlr-yt/internal/server/webapi"
	"github.com/cufee/feedlr-yt/internal/sessions"
	"go.laravel.com/auth"
	"go.laravel.com/routing"
	"go.laravel.com/web"
	"go.laravel.com/webtest"
)

func testFrontend(t *testing.T, assets fs.FS, db database.Client) *Frontend {
	t.Helper()
	u, err := NewFrontend(assets, &logic.Library{DB: db})
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func frontendClient(t *testing.T, u *Frontend, middleware ...web.Middleware) *webtest.Client {
	t.Helper()
	t.Setenv("MAINTENANCE_MODE", "")
	route := routing.New().Middleware(web.MiddlewareFunc(u.RequestMetrics), web.MiddlewareFunc(u.Middleware))
	u.Register(route.Middleware(middleware...))
	handler, err := route.Handler()
	if err != nil {
		t.Fatal(err)
	}
	return webtest.New(t, &web.Kernel{Handler: handler}).WithoutRedirects()
}

type frontendSessions struct{ database.SessionsClient }

func (frontendSessions) GetSessionReadOnly(_ context.Context, id string) (*models.Session, error) {
	return &models.Session{ID: id, UserID: null.StringFrom("viewer"), ExpiresAt: time.Now().Add(time.Hour), Deleted: id == "revoked"}, nil
}

func TestFrontendLoginRedirectUsesReadOnlySession(t *testing.T) {
	t.Setenv("FEEDLR_VITE_URL", "")
	sc, err := sessions.New(frontendSessions{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	u := testFrontend(t, frontendFixture(), nil)
	api := webapi.New(u.library, sc, nil, nil, nil, nil)
	app := frontendClient(t, u, auth.Via(api.Identify).Optional())
	for _, path := range []string{"/", "/login"} {
		app.WithCookie("session_id", "active").Get(path).AssertFound().AssertRedirect("/app").
			AssertHeaderContains("Cache-Control", "no-store").AssertHeaderMissing("Set-Cookie")
		app.WithCookie("session_id", "revoked").Get(path).AssertOK().AssertSeeHTML(`id="root"`)
	}
}

type metadataFixtureDB struct{ database.Client }

func (metadataFixtureDB) GetVideoByID(context.Context, string, ...database.VideoQuery) (*models.Video, error) {
	return &models.Video{ID: "abcdefghijk", ChannelID: "creator", Title: "A title &amp; a story", Description: "<p>A clear &amp; useful description</p><script>alert(1)</script>", Duration: 125}, nil
}
func (metadataFixtureDB) GetChannel(context.Context, string, ...database.ChannelQuery) (*models.Channel, error) {
	return &models.Channel{ID: "creator", Title: "A creator", Description: "A channel description"}, nil
}

func TestFrontendPublicMetadataBeforeJavaScript(t *testing.T) {
	t.Setenv("FEEDLR_VITE_URL", "")
	app := frontendClient(t, testFrontend(t, frontendFixture(), metadataFixtureDB{}))
	for _, item := range []struct {
		path     string
		required []string
	}{
		{"/video/abcdefghijk?return=%2Fapp", []string{`<title data-feedlr-head>A title &amp; a story · Feedlr</title>`, `name="author" content="A creator"`, `property="video:duration" content="125"`, `property="og:video:duration" content="125"`, `itemprop="duration" content="PT125S"`, `content="A clear &amp; useful description"`, `rel="canonical" href="http://example.com/video/abcdefghijk"`, `/thumb/video/abcdefghijk/maxresdefault`}},
		{"/channel/creator", []string{`<title data-feedlr-head>A creator · Feedlr</title>`, `content="A channel description"`, `/thumb/channel/creator`}},
	} {
		response := app.Get("http://example.com" + item.path).AssertOK().AssertDontSee("alert(1)")
		for _, required := range item.required {
			response.AssertSeeHTML(required)
		}
	}
}

func TestFrontendMetadataLookupIsBounded(t *testing.T) {
	t.Setenv("FEEDLR_VITE_URL", "")
	u := testFrontend(t, frontendFixture(), nil)
	occupyMetadataWorkers(t, u)
	if _, ok := u.publicMetadata(context.Background(), "video", "abcdefghijk"); ok {
		t.Fatal("saturated metadata worker pool should use the default metadata")
	}
}

type metadataOutageDB struct{ metadataFixtureDB }

func (db metadataOutageDB) GetVideoByID(ctx context.Context, id string, queries ...database.VideoQuery) (*models.Video, error) {
	if id != "abcdefghijk" {
		return nil, sql.ErrNoRows
	}
	return db.metadataFixtureDB.GetVideoByID(ctx, id, queries...)
}

func occupyMetadataWorkers(t *testing.T, u *Frontend) {
	t.Helper()
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	started := make(chan struct{})
	u.metadata = func(ctx context.Context, _, _ string) (frontendMetadata, error) {
		started <- struct{}{}
		<-release
		return frontendMetadata{}, ctx.Err()
	}
	for range cap(u.metadataSlots) {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			u.publicMetadata(ctx, "video", "uncached")
		}()
		<-started
		cancel()
		<-done
	}
}

func TestFrontendCachedMetadataSurvivesProviderSaturation(t *testing.T) {
	t.Setenv("FEEDLR_VITE_URL", "")
	u := testFrontend(t, frontendFixture(), metadataOutageDB{})
	occupyMetadataWorkers(t, u)
	app := frontendClient(t, u)
	for _, item := range []struct{ path, title, artwork string }{
		{"/video/abcdefghijk", "A title &amp; a story", "/thumb/video/abcdefghijk/maxresdefault"},
		{"/channel/creator", "A creator", "/thumb/channel/creator"},
	} {
		app.Get("http://example.com" + item.path).AssertOK().
			AssertSeeHTML(`<title data-feedlr-head>` + item.title + ` · Feedlr</title>`).
			AssertSeeHTML(`content="http://example.com` + item.artwork + `"`).AssertDontSee("alert(1)")
	}
}

func frontendFixture() fstest.MapFS {
	return fstest.MapFS{
		"assets/ui/manifest.json":         {Data: []byte(`{"index.html":{"file":"assets/app-123.js","imports":["_vendor.js"],"css":["assets/app-123.css"]},"_vendor.js":{"file":"assets/vendor-456.js","css":["assets/vendor-456.css"]}}`)},
		"assets/ui/assets/app-123.js":     {Data: []byte(`import "./vendor-456.js";`)},
		"assets/ui/assets/vendor-456.js":  {Data: []byte(`export const version=1;`)},
		"assets/ui/assets/app-123.css":    {Data: []byte(`body{color:white}`)},
		"assets/ui/assets/vendor-456.css": {Data: []byte(`:root{color-scheme:dark}`)},
	}
}

func TestFrontendAssetsPreserveVitePathsAndHeaders(t *testing.T) {
	t.Setenv("FEEDLR_VITE_URL", "")
	app := frontendClient(t, testFrontend(t, frontendFixture(), nil))
	for _, name := range []string{"app-123.js", "vendor-456.js", "app-123.css"} {
		response := app.Get("/ui-assets/assets/" + name).AssertOK().AssertHeaderMissing("Location")
		if response.Body == "" {
			t.Fatalf("asset %s: empty body", name)
		}
		assertFrontendAssetCachePolicy(t, response, "public, max-age=31536000, immutable")
	}
	response := app.Head("/ui-assets/assets/app-123.js").AssertOK().AssertHeaderContains("Content-Type", "javascript").
		AssertHeader("Content-Length", strconv.Itoa(len(`import "./vendor-456.js";`)))
	if response.Body != "" {
		t.Fatalf("HEAD body: %q", response.Body)
	}
}

func assertFrontendAssetCachePolicy(t *testing.T, response *webtest.Response, want string) {
	t.Helper()
	for _, header := range []string{"Cache-Control", "CDN-Cache-Control", "Cloudflare-CDN-Cache-Control"} {
		response.AssertHeader(header, want)
	}
}

func TestFrontendAssetFailuresCannotBeCached(t *testing.T) {
	t.Setenv("FEEDLR_VITE_URL", "")
	app := frontendClient(t, testFrontend(t, frontendFixture(), nil))
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		for _, name := range []string{"assets/missing.js", "assets/missing.css", "manifest-missing.json", ".private.js", "assets/../app-123.js", "assets//app-123.js", "assets/%2e%2e/manifest.json", ""} {
			t.Run(method+"/"+name, func(t *testing.T) {
				response := app.Do(httptest.NewRequest(method, "/ui-assets/"+name, nil)).AssertNotFound().
					AssertHeader("X-Content-Type-Options", "nosniff").AssertHeaderMissing("Location").AssertHeaderContains("Content-Type", "text/plain")
				assertFrontendAssetCachePolicy(t, response, "no-store")
				if method == http.MethodHead && response.Body != "" {
					t.Fatalf("HEAD error body: %q", response.Body)
				}
			})
		}
	}
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodOptions} {
		t.Run(method, func(t *testing.T) {
			response := app.Do(httptest.NewRequest(method, "/ui-assets/assets/app-123.js", nil)).
				AssertMethodNotAllowed().AssertHeader("Allow", "GET, HEAD")
			assertFrontendAssetCachePolicy(t, response, "no-store")
		})
	}
}

func TestFrontendUnversionedAssetsRequireRevalidation(t *testing.T) {
	t.Setenv("FEEDLR_VITE_URL", "")
	app := frontendClient(t, testFrontend(t, frontendFixture(), nil))
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		response := app.Do(httptest.NewRequest(method, "/ui-assets/manifest.json", nil)).AssertOK().AssertHeaderContains("Content-Type", "application/json")
		assertFrontendAssetCachePolicy(t, response, "no-cache")
	}
}

func TestFrontendManifestAndDocument(t *testing.T) {
	t.Setenv("FEEDLR_VITE_URL", "")
	fixture := frontendFixture()
	app := frontendClient(t, testFrontend(t, fixture, nil))
	response := app.Get("/").AssertOK().AssertHeader("Cache-Control", "no-store")
	for _, required := range []string{`id="root"`, `/ui-assets/assets/app-123.js`, `/ui-assets/assets/vendor-456.js`, `/ui-assets/assets/vendor-456.css`, `rel="manifest"`, `property="og:title"`} {
		response.AssertSeeHTML(required)
	}
	delete(fixture, "assets/ui/assets/vendor-456.js")
	if _, err := NewFrontend(fixture, &logic.Library{}); err == nil {
		t.Fatal("missing imported chunk should reject incomplete build")
	}
}

func TestFrontendMetadataEscapesUntrustedText(t *testing.T) {
	t.Setenv("FEEDLR_VITE_URL", "")
	u := testFrontend(t, frontendFixture(), nil)
	u.metadata = func(context.Context, string, string) (frontendMetadata, error) {
		return frontendMetadata{title: `A </title><script>alert(1)</script> title`, description: `" onload="alert(2)`}, nil
	}
	frontendClient(t, u).Get("/video/abcdefghijk").AssertOK().AssertDontSeeHTML(`<script>alert(1)`).
		AssertDontSeeHTML(`content="" onload=`).AssertSeeHTML(`&lt;/title&gt;`).AssertSeeHTML(`&#34; onload=&#34;alert(2)`)
}

func TestFrontendDevelopmentAndMaintenance(t *testing.T) {
	t.Setenv("FEEDLR_VITE_URL", "http://127.0.0.1:5173")
	app := frontendClient(t, testFrontend(t, fstest.MapFS{}, nil))
	response := app.Get("/").AssertOK()
	for _, required := range []string{`http://127.0.0.1:5173/@vite/client`, `http://127.0.0.1:5173/src/main.tsx`, `__vite_plugin_react_preamble_installed__`} {
		response.AssertSeeHTML(required)
	}
	t.Setenv("MAINTENANCE_MODE", "true")
	app.Get("/api/v1/feed").AssertServiceUnavailable().AssertHeaderContains("Content-Type", "application/json").
		AssertHeader("Retry-After", "60").AssertJSONPath("error.code", "maintenance")
	app.Get("/app").AssertServiceUnavailable().AssertHeader("Retry-After", "60").AssertSee("We’ll be right back").AssertDontSee("@vite/client")
}

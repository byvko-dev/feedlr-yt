package server

import (
	"crypto/sha256"
	"fmt"
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"
)

type assetAccessFS struct {
	fs.FS
	opened []string
}

func (f *assetAccessFS) Open(name string) (fs.File, error) {
	f.opened = append(f.opened, name)
	return f.FS.Open(name)
}

func TestStaticWithCacheMiddlewareOnlyReadsConfiguredSubtree(t *testing.T) {
	t.Setenv("FEEDLR_VITE_URL", "http://127.0.0.1:5173")
	assets := &assetAccessFS{FS: fstest.MapFS{
		"assets/css/fixture.css":      {Data: []byte("body { color: white; }")},
		"web/node_modules/fixture.js": {Data: []byte("unrelated dependency")},
		"private-fixture.txt":         {Data: []byte("unrelated document")},
	}}
	app := frontendClient(t, testFrontend(t, assets, nil))
	app.Get("/assets/private-fixture.txt").AssertNotFound()
	app.Get("/assets/%2e%2e/private-fixture.txt").AssertNotFound()
	for _, name := range assets.opened {
		if name != "assets" && !strings.HasPrefix(name, "assets/") {
			t.Errorf("asset server opened unrelated path %q", name)
		}
	}
}

func TestStaticWithCacheMiddlewareServesHashedAssetURL(t *testing.T) {
	t.Setenv("FEEDLR_VITE_URL", "")
	assets := frontendFixture()
	css := []byte("body { color: white; }")
	assets["assets/css/fixture.css"] = &fstest.MapFile{Data: css}
	assets["assets/favicon.png"] = &fstest.MapFile{Data: []byte("icon")}
	app := frontendClient(t, testFrontend(t, assets, nil))
	t.Setenv("MAINTENANCE_MODE", "true")
	app.Get("/app").AssertServiceUnavailable()
	app.Get("/favicon.png").AssertOK().AssertHeader("Cache-Control", "public, max-age=86400").AssertSee("icon")
	app.Get("/ui-assets/assets/app-123.css").AssertOK().AssertHeader("Cache-Control", "public, max-age=31536000, immutable")
	hashedURL := fmt.Sprintf("/assets/_/%x/css/fixture.css", sha256.Sum256(css))
	app.Get("/assets/css/fixture.css").AssertTemporaryRedirect().AssertRedirect(hashedURL).AssertHeader("Cache-Control", "no-store")
	response := app.Get(hashedURL).AssertOK().AssertHeader("Cache-Control", "public, max-age=31536000, immutable").AssertHeader("Vary", "Accept-Encoding")
	if response.Body != string(css) {
		t.Fatalf("hashed asset body = %q", response.Body)
	}
	app.Get("/assets/_/old/css/fixture.css").AssertNotFound().AssertHeader("Cache-Control", "no-store")
}

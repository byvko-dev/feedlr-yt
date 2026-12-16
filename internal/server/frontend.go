package server

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"html/template"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/cufee/feedlr-yt/internal/database"
	"github.com/cufee/feedlr-yt/internal/logic"
	"github.com/microcosm-cc/bluemonday"
	"go.laravel.com/routing"
	"go.laravel.com/web"
)

type frontendChunk struct {
	File    string   `json:"file"`
	CSS     []string `json:"css"`
	Imports []string `json:"imports"`
}

type Frontend struct {
	assets        fs.FS
	hashes        map[string]string
	library       *logic.Library
	entry         string
	styles        []string
	preloads      []string
	devURL        string
	metadata      func(context.Context, string, string) (frontendMetadata, error)
	metadataSlots chan struct{}
}

func NewFrontend(assets fs.FS, library *logic.Library) (*Frontend, error) {
	// Development passes os.DirFS("."). Scope both hashing and serving to assets.
	files, err := fs.Sub(assets, "assets")
	if err != nil {
		return nil, fmt.Errorf("scope static assets: %w", err)
	}
	hashes, err := getAssetsHashes(files)
	if err != nil {
		return nil, fmt.Errorf("hash static assets: %w", err)
	}
	u := &Frontend{assets: files, hashes: hashes, library: library, metadataSlots: make(chan struct{}, 4)}
	if library.DB != nil {
		u.metadata = u.loadProviderMetadata
	}
	if devURL := strings.TrimRight(os.Getenv("FEEDLR_VITE_URL"), "/"); devURL != "" {
		parsed, err := url.Parse(devURL)
		if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.RawQuery != "" || parsed.Fragment != "" {
			return nil, fmt.Errorf("invalid FEEDLR_VITE_URL")
		}
		u.devURL = devURL
		return u, nil
	}
	data, err := fs.ReadFile(files, "ui/manifest.json")
	if err != nil {
		return nil, fmt.Errorf("load frontend manifest (run npm run build): %w", err)
	}
	var manifest map[string]frontendChunk
	if err := json.Unmarshal(data, &manifest); err != nil {
		return nil, fmt.Errorf("decode frontend manifest: %w", err)
	}
	entry, ok := manifest["index.html"]
	if !ok || entry.File == "" {
		return nil, fmt.Errorf("frontend manifest has no index.html entry")
	}
	seenFiles := map[string]bool{}
	seenCSS := map[string]bool{}
	var collect func(string) error
	collect = func(key string) error {
		if seenFiles[key] {
			return nil
		}
		seenFiles[key] = true
		chunk, ok := manifest[key]
		if !ok || !fs.ValidPath(chunk.File) {
			return fmt.Errorf("invalid frontend chunk %q", key)
		}
		if _, err := fs.Stat(files, "ui/"+chunk.File); err != nil {
			return fmt.Errorf("missing frontend chunk: %w", err)
		}
		for _, dependency := range chunk.Imports {
			if err := collect(dependency); err != nil {
				return err
			}
		}
		for _, css := range chunk.CSS {
			if !fs.ValidPath(css) {
				return fmt.Errorf("invalid frontend stylesheet")
			}
			if _, err := fs.Stat(files, "ui/"+css); err != nil {
				return fmt.Errorf("missing frontend stylesheet: %w", err)
			}
			if !seenCSS[css] {
				u.styles = append(u.styles, "/ui-assets/"+css)
				seenCSS[css] = true
			}
		}
		if key != "index.html" {
			u.preloads = append(u.preloads, "/ui-assets/"+chunk.File)
		}
		return nil
	}
	if err := collect("index.html"); err != nil {
		return nil, err
	}
	u.entry = "/ui-assets/" + entry.File
	return u, nil
}

func (u *Frontend) Register(route *routing.Router) {
	route.Any("/ui-assets", u.asset)
	route.Any("/ui-assets/{name...}", u.asset)
	route.Get("/assets/{name...}", u.staticAsset)
	route.Get("/assets/_/{hash}/{name...}", u.staticAsset)
	route.Get("/favicon.png", func(*web.Request) *web.Response {
		return u.file("favicon.png", "public, max-age=86400")
	})

	// Document navigation always loads the SPA. Authorization belongs to JSON APIs.
	for _, uri := range []string{
		"/", "/error", "/429", "/legal/privacy-policy", "/legal/terms-of-service", "/login",
		"/video/{id}", "/channel/{id}", "/app", "/app/recent", "/app/watch-later",
		"/app/settings/{section?}", "/app/onboarding", "/app/subscriptions",
		"/app/playlists", "/app/playlist/{id}",
	} {
		route.Get(uri, u.page)
	}

	// Laravel fallbacks alone skip non-GET requests and their middleware. Match
	// every method, retaining the fallback for unclean paths rejected by ServeMux.
	route.Any("/{fallback...}", u.fallback)
	route.Fallback(u.fallback)
}

func (u *Frontend) fallback(r *web.Request) *web.Response {
	if r.Is("ui-assets/*") {
		return u.asset(r)
	}
	if r.Is("api/*") {
		return frontendError(http.StatusNotFound, "not_found", "This API endpoint does not exist")
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return frontendError(http.StatusMethodNotAllowed, "method_not_allowed", "This document supports GET and HEAD")
	}
	return u.page(r).WithStatus(http.StatusNotFound)
}

func frontendError(status int, code, message string) *web.Response {
	return web.JSON(map[string]any{"error": map[string]string{"code": code, "message": message}}).WithStatus(status)
}

type frontendDocument struct {
	Title, Description, Image, Kind, Author string
	Canonical, ISODuration                  string
	Duration                                int64
	Styles, Preloads                        []string
	Entry, DevURL                           string
	Maintenance                             bool
}

var frontendTemplate = template.Must(template.New("frontend").Parse(`<!doctype html>
<html lang="en"><head><meta charset="UTF-8"><meta name="viewport" content="width=device-width, initial-scale=1, interactive-widget=resizes-content"><meta name="color-scheme" content="dark"><meta name="theme-color" content="#101014">
<title data-feedlr-head>{{.Title}}</title><meta data-feedlr-head name="description" content="{{.Description}}"><meta data-feedlr-head property="og:title" content="{{.Title}}"><meta data-feedlr-head property="og:type" content="{{.Kind}}"><meta data-feedlr-head property="og:description" content="{{.Description}}"><meta data-feedlr-head property="og:image" content="{{.Image}}"><meta data-feedlr-head name="twitter:card" content="summary_large_image"><meta data-feedlr-head name="twitter:title" content="{{.Title}}"><meta data-feedlr-head name="twitter:description" content="{{.Description}}"><meta data-feedlr-head name="twitter:image" content="{{.Image}}"><meta data-feedlr-head name="twitter:image:alt" content="{{.Title}}">{{if .Canonical}}<link data-feedlr-head rel="canonical" href="{{.Canonical}}"><meta data-feedlr-head property="og:url" content="{{.Canonical}}">{{end}}{{if .Author}}<meta data-feedlr-head name="author" content="{{.Author}}">{{end}}{{if .Duration}}<meta data-feedlr-head property="video:duration" content="{{.Duration}}"><meta data-feedlr-head property="og:video:duration" content="{{.Duration}}"><meta data-feedlr-head itemprop="duration" content="{{.ISODuration}}">{{end}}
<link rel="icon" href="/assets/favicon.png"><link rel="manifest" href="/assets/app.webmanifest">{{range .Styles}}<link rel="stylesheet" href="{{.}}">{{end}}{{range .Preloads}}<link rel="modulepreload" href="{{.}}">{{end}}
{{if .DevURL}}<script type="module">import RefreshRuntime from "{{.DevURL}}/@react-refresh"; RefreshRuntime.injectIntoGlobalHook(window); window.$RefreshReg$=()=>{}; window.$RefreshSig$=()=>type=>type; window.__vite_plugin_react_preamble_installed__=true;</script><script type="module" src="{{.DevURL}}/@vite/client"></script><script type="module" src="{{.DevURL}}/src/main.tsx"></script>{{else if not .Maintenance}}<script type="module" src="{{.Entry}}"></script>{{end}}
</head><body>{{if .Maintenance}}<main style="max-width:42rem;margin:15vh auto;padding:2rem;font:1rem/1.7 system-ui;color:#f4f3f7;background:#1c1c23;border-radius:1rem"><h1>We’ll be right back</h1><p>Feedlr is taking a short break for maintenance. Please try again soon.</p></main>{{else}}<div id="root"></div><noscript><main><h1>Feedlr</h1><p>Enable JavaScript to use your feed and media player.</p></main></noscript>{{end}}</body></html>`))

func (u *Frontend) page(r *web.Request) *web.Response {
	if (r.URL.Path == "/" || r.URL.Path == "/login") && viewer(r) != "" {
		return web.Redirect("/app")
	}
	doc := frontendDocument{Title: "Feedlr · Your favorites, at your pace", Description: "A thoughtful home for the YouTube channels and podcasts you choose.", Image: r.Root() + "/assets/og.jpg", Kind: "website", Entry: u.entry, Styles: u.styles, Preloads: u.preloads, DevURL: u.devURL}
	doc.Canonical = r.Root() + r.URL.EscapedPath()
	if id := r.PathValue("id"); id != "" && u.metadata != nil && r.Is("video/*", "channel/*") {
		kind := "channel"
		if r.Is("video/*") {
			kind = "video"
		}
		if metadata, ok := u.publicMetadata(r.Context(), kind, id); ok {
			doc.Title = html.UnescapeString(metadata.title) + " · Feedlr"
			doc.Description = plainDescription(metadata.description)
			doc.Author = html.UnescapeString(metadata.author)
			doc.Image = r.Root() + metadata.image
			if kind == "video" {
				doc.Kind, doc.Duration = "video.episode", metadata.duration
				doc.ISODuration = fmt.Sprintf("PT%dS", metadata.duration)
			}
		}
	}
	return renderFrontend(doc)
}

type frontendMetadata struct {
	title, description, image, author string
	duration                          int64
}

func plainDescription(value string) string {
	return strings.Join(strings.Fields(html.UnescapeString(bluemonday.StrictPolicy().Sanitize(value))), " ")
}

// Cached public metadata remains available even when upstream requests occupy
// every provider worker. The shared deadline also bounds context-aware DB reads.
func (u *Frontend) publicMetadata(parent context.Context, kind, id string) (frontendMetadata, bool) {
	ctx, cancel := context.WithTimeout(parent, 1500*time.Millisecond)
	defer cancel()
	if u.library != nil && u.library.DB != nil {
		cached, err := u.loadCachedMetadata(ctx, kind, id)
		if err == nil {
			return cached, true
		}
		if !database.IsErrNotFound(err) {
			return frontendMetadata{}, false
		}
	}
	if u.metadata == nil || ctx.Err() != nil {
		return frontendMetadata{}, false
	}
	// Legacy video provider calls can outlive the document deadline. Bound only
	// those calls, so a slow upstream cannot starve local cache hits.
	select {
	case u.metadataSlots <- struct{}{}:
	default:
		return frontendMetadata{}, false
	}
	type result struct {
		value frontendMetadata
		err   error
	}
	ready := make(chan result, 1)
	go func() {
		defer func() { <-u.metadataSlots }()
		value, err := u.metadata(ctx, kind, id)
		ready <- result{value, err}
	}()
	select {
	case response := <-ready:
		return response.value, response.err == nil
	case <-ctx.Done():
		return frontendMetadata{}, false
	}
}

func (u *Frontend) loadCachedMetadata(ctx context.Context, kind, id string) (frontendMetadata, error) {
	if kind == "video" {
		video, err := u.library.DB.GetVideoByID(ctx, id)
		if err != nil {
			return frontendMetadata{}, err
		}
		metadata := frontendMetadata{title: video.Title, description: video.Description, duration: video.Duration, image: "/thumb/video/" + url.PathEscape(id) + "/maxresdefault"}
		if channel, err := u.library.DB.GetChannel(ctx, video.ChannelID); err == nil {
			metadata.author = channel.Title
		}
		return metadata, nil
	}
	channel, err := u.library.DB.GetChannel(ctx, id)
	if err != nil {
		return frontendMetadata{}, err
	}
	return frontendMetadata{title: channel.Title, description: channel.Description, image: "/thumb/channel/" + url.PathEscape(id)}, nil
}

func (u *Frontend) loadProviderMetadata(ctx context.Context, kind, id string) (frontendMetadata, error) {
	if u.library.YouTube == nil || (kind == "video" && strings.HasPrefix(id, "pe_")) || (kind == "channel" && strings.HasPrefix(id, "ps_")) {
		return frontendMetadata{}, fmt.Errorf("public metadata provider unavailable")
	}
	if kind == "video" {
		video, err := u.library.GetVideoByID(ctx, id)
		return frontendMetadata{title: video.Title, description: video.Description, author: video.Channel.Title, duration: int64(video.Duration), image: "/thumb/video/" + url.PathEscape(id) + "/maxresdefault"}, err
	}
	channel, _, err := u.library.CacheChannel(ctx, id)
	if err != nil {
		return frontendMetadata{}, err
	}
	return frontendMetadata{title: channel.Title, description: channel.Description, image: "/thumb/channel/" + url.PathEscape(id)}, nil
}

func renderFrontend(doc frontendDocument) *web.Response {
	var body strings.Builder
	if err := frontendTemplate.Execute(&body, doc); err != nil {
		return web.Fail(err)
	}
	return web.HTML(body.String()).WithHeader("Cache-Control", "no-store").WithHeader("X-Content-Type-Options", "nosniff")
}

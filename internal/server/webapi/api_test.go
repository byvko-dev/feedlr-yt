package webapi

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aarondl/null/v9"
	"github.com/cufee/feedlr-yt/internal/database"
	"github.com/cufee/feedlr-yt/internal/database/dbtest"
	"github.com/cufee/feedlr-yt/internal/database/models"
	"github.com/cufee/feedlr-yt/internal/logic"
	"github.com/cufee/feedlr-yt/internal/sessions"
	"github.com/go-webauthn/webauthn/webauthn"
	"github.com/segmentio/ksuid"
	laravel "go.laravel.com"
	"go.laravel.com/auth"
	"go.laravel.com/config"
	"go.laravel.com/db"
	"go.laravel.com/db/postgres"
	"go.laravel.com/routing"
	"go.laravel.com/web"
)

type fixture struct {
	app          http.Handler
	api          *API
	conn         *db.DB
	db           database.Client
	session      string
	otherSession string
	schemas      map[string]any
}

func apiApp(t *testing.T, api *API) http.Handler {
	t.Helper()
	app, err := laravel.New(laravel.Options{
		Env: config.NewEnv(map[string]string{"APP_ENV": "testing", "LOG_LEVEL": "error"}),
		Routes: laravel.Routes{Bare: func(route *routing.Router, _ *config.Config) {
			api.Register(route.Middleware(auth.Via(api.Identify).Optional()))
		}},
		Errors: web.Errors{Render: RenderError},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Close() })
	return app
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	ctx := t.Context()
	conn, err := db.Open(db.Config{URL: dbtest.URL(t)}, postgres.Driver)
	if err != nil {
		t.Fatal(err)
	}
	db := database.New(conn)
	t.Cleanup(func() { _ = db.Close() })
	for _, id := range []string{"viewer", "other"} {
		if _, err = db.CreateUser(ctx, id, id); err != nil {
			t.Fatal(err)
		}
	}
	channel := &models.Channel{ID: "show", Title: "A podcast", Description: "A show", Thumbnail: "https://images.example.test/art.jpg", FeedUpdatedAt: time.Now()}
	if err = db.UpsertChannel(ctx, channel); err != nil {
		t.Fatal(err)
	}
	if err = db.UpsertPodcastShow(ctx, &models.PodcastShow{ID: "show", FeedURL: "https://example.test/feed.xml"}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"pe_first", "pe_second"} {
		if err = db.UpsertVideos(ctx, &models.Video{ID: id, ChannelID: "show", Title: "An episode", Description: `<p>Episode <strong>notes</strong></p><script>alert(1)</script>`, Type: "podcast_episode", Duration: 3600, MediaURL: null.StringFrom("https://example.test/audio.mp3"), PublishedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = db.NewSubscription(ctx, "viewer", "show"); err != nil {
		t.Fatal(err)
	}
	sc, err := sessions.New(db, nil)
	if err != nil {
		t.Fatal(err)
	}
	makeSession := func(id string) string {
		s, err := db.CreateSession(ctx, &models.Session{
			ID:        ksuid.New().String(),
			UserID:    null.StringFrom(id),
			ExpiresAt: time.Now().Add(7 * 24 * time.Hour),
		})
		if err != nil {
			t.Fatal(err)
		}
		return s.ID
	}
	wa, err := webauthn.New(&webauthn.Config{RPDisplayName: "Feedlr", RPID: "example.com", RPOrigins: []string{"http://example.com"}})
	if err != nil {
		t.Fatal(err)
	}
	podcasts := logic.NewPodcasts(nil, nil, nil)
	t.Cleanup(podcasts.Close)
	api := New(&logic.Library{DB: db, Podcasts: podcasts}, sc, wa, nil, nil)
	return &fixture{app: apiApp(t, api), api: api, conn: conn, db: db, session: makeSession("viewer"), otherSession: makeSession("other")}
}

func (f *fixture) request(t *testing.T, method, path, body, session, origin string) (*http.Response, any) {
	t.Helper()
	req := httptest.NewRequest(method, "http://example.com/api/v1"+path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if session != "" {
		req.AddCookie(&http.Cookie{Name: "session_id", Value: session})
	}
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	return f.serve(t, req)
}

func (f *fixture) serve(t *testing.T, req *http.Request) (*http.Response, any) {
	t.Helper()
	w := httptest.NewRecorder()
	f.app.ServeHTTP(w, req)
	res := w.Result()
	defer res.Body.Close()
	if res.Header.Get("Location") != "" || res.Header.Get("HX-Redirect") != "" || res.Header.Get("Cache-Control") != "private, no-store" {
		t.Fatalf("%s %s: redirect or cacheable response: %v", req.Method, req.URL, res.Header)
	}
	if res.StatusCode == 204 {
		if w.Body.Len() != 0 {
			t.Fatalf("%s %s: unexpected 204 body: %s", req.Method, req.URL, w.Body)
		}
		return res, nil
	}
	var value any
	if !strings.HasPrefix(res.Header.Get("Content-Type"), "application/json") || json.Unmarshal(w.Body.Bytes(), &value) != nil {
		t.Fatalf("%s %s returned non-JSON %d: %s", req.Method, req.URL, res.StatusCode, w.Body)
	}
	if res.StatusCode >= 400 {
		f.check(t, value, "Error")
	}
	return res, value
}

func (f *fixture) check(t *testing.T, value any, schema string) {
	t.Helper()
	if f.schemas == nil {
		doc, err := os.ReadFile("../../../api/frontend.openapi.json")
		if err != nil {
			t.Fatal(err)
		}
		var spec struct {
			Components struct{ Schemas map[string]any }
		}
		if err := json.Unmarshal(doc, &spec); err != nil {
			t.Fatal(err)
		}
		f.schemas = spec.Components.Schemas
	}
	if err := validate(value, f.schemas[schema], f.schemas); err != nil {
		t.Fatalf("response violates %s: %v\n%#v", schema, err, value)
	}
}

// Validate the schema constructs used in this contract against actual HTTP
// output, including discriminated variants and accidental null arrays.
func validate(v, definition any, schemas map[string]any) error {
	s := definition.(map[string]any)
	if name, ok := s["$ref"].(string); ok {
		return validate(v, schemas[strings.TrimPrefix(name, "#/components/schemas/")], schemas)
	}
	if alternatives, ok := s["oneOf"].([]any); ok {
		matches := 0
		for _, a := range alternatives {
			if validate(v, a, schemas) == nil {
				matches++
			}
		}
		if matches != 1 {
			return fmt.Errorf("oneOf matched %d variants", matches)
		}
		return nil
	}
	if values, ok := s["enum"].([]any); ok {
		found := false
		for _, e := range values {
			if e == v {
				found = true
			}
		}
		if !found {
			return fmt.Errorf("%v is outside enum", v)
		}
	}
	if alternatives, ok := s["type"].([]any); ok {
		for _, typ := range alternatives {
			clone := map[string]any{}
			for k, x := range s {
				clone[k] = x
			}
			clone["type"] = typ
			if validate(v, clone, schemas) == nil {
				return nil
			}
		}
		return fmt.Errorf("invalid nullable value %v", v)
	}
	switch s["type"] {
	case "null":
		if v != nil {
			return fmt.Errorf("expected null")
		}
	case "string":
		if _, ok := v.(string); !ok {
			return fmt.Errorf("expected string, got %T", v)
		}
	case "boolean":
		if _, ok := v.(bool); !ok {
			return fmt.Errorf("expected bool, got %T", v)
		}
	case "integer", "number":
		n, ok := v.(float64)
		if !ok {
			return fmt.Errorf("expected number, got %T", v)
		}
		if s["type"] == "integer" && n != math.Trunc(n) {
			return fmt.Errorf("expected integer")
		}
	case "array":
		list, ok := v.([]any)
		if !ok {
			return fmt.Errorf("expected array, got %T", v)
		}
		for _, item := range list {
			if err := validate(item, s["items"], schemas); err != nil {
				return err
			}
		}
	case "object":
		o, ok := v.(map[string]any)
		if !ok {
			return fmt.Errorf("expected object, got %T", v)
		}
		properties, _ := s["properties"].(map[string]any)
		if required, ok := s["required"].([]any); ok {
			for _, key := range required {
				if _, exists := o[key.(string)]; !exists {
					return fmt.Errorf("missing %s", key)
				}
			}
		}
		for key, x := range o {
			if p, exists := properties[key]; exists {
				if err := validate(x, p, schemas); err != nil {
					return fmt.Errorf("%s: %w", key, err)
				}
			} else if s["additionalProperties"] == false {
				return fmt.Errorf("unexpected %s", key)
			} else if p, ok := s["additionalProperties"].(map[string]any); ok {
				if err := validate(x, p, schemas); err != nil {
					return fmt.Errorf("%s: %w", key, err)
				}
			}
		}
	}
	return nil
}

func TestAPIReadsUseThePublishedWireContract(t *testing.T) {
	f := newFixture(t)
	for _, tc := range []struct{ path, schema, session string }{
		{"/feed", "Feed", f.session},
		{"/history", "MediaList", f.session},
		{"/watch-later", "MediaList", f.session},
		{"/subscriptions", "ChannelList", f.session},
		{"/playlists", "PlaylistList", f.session},
		{"/settings", "Settings", f.session},
		{"/session", "Session", f.session},
		{"/session", "Session", ""},
		{"/channels/show", "ChannelDetail", ""},
	} {
		res, v := f.request(t, "GET", tc.path, "", tc.session, "")
		if res.StatusCode != 200 {
			t.Fatalf("%s: %d %#v", tc.path, res.StatusCode, v)
		}
		f.check(t, v, tc.schema)
	}
	res, v := f.request(t, "GET", "/media/pe_first", "", "", "")
	f.check(t, v, "MediaDetail")
	detail := v.(map[string]any)
	item := detail["item"].(map[string]any)
	if res.StatusCode != 200 || detail["authenticated"] != false || detail["reportProgress"] != false || item["kind"] != "podcast" || item["streamUrl"] != "/media/stream/pe_first" || item["artworkUrl"] != "/thumb/channel/show" || item["artworkUrl"] != item["channel"].(map[string]any)["artworkUrl"] {
		t.Fatalf("guest media/notes contract: %#v", v)
	}
	if html, _ := item["descriptionHtml"].(string); !strings.Contains(html, "notes") || strings.Contains(html, "<script") {
		t.Fatalf("unsafe or missing episode notes: %s", html)
	}
}

func TestAPICachedChannelWithoutYouTubeClient(t *testing.T) {
	f := newFixture(t)
	channel := &models.Channel{ID: "UCabcdefghijklmnopqrstuv", Title: "Cached channel"}
	if err := f.db.UpsertChannel(t.Context(), channel); err != nil {
		t.Fatal(err)
	}
	video := &models.Video{ID: "abcdefghijk", ChannelID: channel.ID, Title: "Cached video", Type: "video", PublishedAt: time.Now()}
	if err := f.db.UpsertVideos(t.Context(), video); err != nil {
		t.Fatal(err)
	}
	res, value := f.request(t, "GET", "/channels/"+channel.ID, "", "", "")
	if res.StatusCode != http.StatusOK {
		t.Fatalf("cached channel: %d %#v", res.StatusCode, value)
	}
	f.check(t, value, "ChannelDetail")
	detail := value.(map[string]any)
	got := detail["channel"].(map[string]any)
	items := detail["items"].([]any)
	if got["title"] != channel.Title || got["source"] != "youtube" || len(items) != 1 || items[0].(map[string]any)["id"] != video.ID || items[0].(map[string]any)["artworkUrl"] != "/thumb/video/abcdefghijk/sddefault" {
		t.Fatalf("unexpected cached channel: %#v", detail)
	}
	res, value = f.request(t, "GET", "/channels/missing", "", "", "")
	if res.StatusCode != http.StatusNotFound {
		t.Fatalf("uncached channel: %d %#v", res.StatusCode, value)
	}
}

func TestAPIExplicitIntentVisibilityCompletionAndSettings(t *testing.T) {
	f := newFixture(t)
	for _, id := range []string{"pe_first", "pe_second", "pe_second"} {
		res, v := f.request(t, "PUT", "/watch-later/"+id, `{"present":true}`, f.session, "http://example.com")
		if res.StatusCode != 200 {
			t.Fatalf("pin: %d %#v", res.StatusCode, v)
		}
		f.check(t, v, "WatchLaterMembership")
	}
	res, v := f.request(t, "GET", "/watch-later?limit=1&offset=0", "", f.session, "")
	f.check(t, v, "MediaList")
	if res.StatusCode != 200 || v.(map[string]any)["page"].(map[string]any)["hasMore"] != true {
		t.Fatalf("pagination: %#v", v)
	}
	for _, body := range []string{`{"hidden":true}`, `{"progressSeconds":3300}`} {
		res, v = f.request(t, "PATCH", "/media/pe_first/state", body, f.session, "http://example.com")
		if res.StatusCode != 204 {
			t.Fatalf("state: %d %#v", res.StatusCode, v)
		}
	}
	res, v = f.request(t, "GET", "/media/pe_first", "", f.session, "")
	f.check(t, v, "MediaDetail")
	item := v.(map[string]any)["item"].(map[string]any)
	if res.StatusCode != 200 || item["hidden"] != true || item["completed"] != true || item["inWatchLater"] != false {
		t.Fatalf("progress/visibility/completion: %#v", v)
	}
	res, v = f.request(t, "PATCH", "/media/pe_first/state", `{"hidden":false}`, f.session, "")
	if res.StatusCode != 204 {
		t.Fatalf("unhide: %d %#v", res.StatusCode, v)
	}
	res, v = f.request(t, "GET", "/media/pe_first", "", f.session, "")
	f.check(t, v, "MediaDetail")
	item = v.(map[string]any)["item"].(map[string]any)
	if res.StatusCode != 200 || item["hidden"] != false || item["progressSeconds"] != float64(3300) {
		t.Fatalf("unhide lost progress or visibility: %#v", item)
	}
	res, v = f.request(t, "PUT", "/watch-later/pe_second", `{"present":false}`, f.session, "")
	if res.StatusCode != 200 || v.(map[string]any)["present"] != false {
		t.Fatalf("explicit removal: %d %#v", res.StatusCode, v)
	}
	res, v = f.request(t, "GET", "/watch-later", "", f.session, "")
	if res.StatusCode != 200 || len(v.(map[string]any)["items"].([]any)) != 0 {
		t.Fatalf("duplicate or completed items left in watch later: %#v", v)
	}
	res, v = f.request(t, "PATCH", "/settings", `{"sponsorBlock":{"enabled":false,"categories":[]}}`, f.session, "")
	if res.StatusCode != 204 {
		t.Fatalf("preferences: %d %#v", res.StatusCode, v)
	}
	res, v = f.request(t, "PATCH", "/settings", `{"sponsorBlock":{"enabled":true},"podcastSegments":{"categories":["unknown"]}}`, f.session, "")
	if res.StatusCode != 422 {
		t.Fatalf("invalid partial preferences: %d %#v", res.StatusCode, v)
	}
	res, v = f.request(t, "PATCH", "/media/pe_first/state", `{"volume":0}`, f.session, "")
	if res.StatusCode != 204 {
		t.Fatalf("muted volume: %#v", v)
	}
	for _, skip := range []bool{true, false} { // Skipping on TV is on until the viewer turns it off.
		_, v = f.request(t, "GET", "/settings", "", f.session, "")
		if got := v.(map[string]any)["tvSync"].(map[string]any)["skipSegments"]; got != skip {
			t.Fatalf("TV skipping = %v, want %v", got, skip)
		}
		res, v = f.request(t, "PATCH", "/settings", `{"tvSync":{"skipSegments":false}}`, f.session, "")
		if res.StatusCode != 204 {
			t.Fatalf("TV skip preference: %d %#v", res.StatusCode, v)
		}
	}
	_, v = f.request(t, "GET", "/settings", "", f.session, "")
	f.check(t, v, "Settings")
	settings := v.(map[string]any)
	if settings["volume"] != float64(0) || settings["sponsorBlock"].(map[string]any)["enabled"] != false || len(settings["sponsorBlock"].(map[string]any)["categories"].([]any)) != 0 {
		t.Fatalf("partial preferences overwritten: %#v", v)
	}
}

func TestAPIPlaylistOwnershipAndRealMutations(t *testing.T) {
	f := newFixture(t)
	res, v := f.request(t, "POST", "/playlists", `{"name":"My queue","description":"A collection"}`, f.session, "")
	if res.StatusCode != 201 {
		t.Fatalf("create: %d %#v", res.StatusCode, v)
	}
	f.check(t, v, "Playlist")
	id := v.(map[string]any)["id"].(string)
	res, v = f.request(t, "PATCH", "/playlists/"+id, `{"name":"Stolen"}`, f.otherSession, "")
	if res.StatusCode != 404 {
		t.Fatalf("cross-user write: %d %#v", res.StatusCode, v)
	}
	for range 2 {
		res, v = f.request(t, "PUT", "/playlists/"+id+"/items/pe_first", `{"present":true}`, f.session, "")
		if res.StatusCode != 204 {
			t.Fatalf("membership: %d %#v", res.StatusCode, v)
		}
	}
	_, v = f.request(t, "GET", "/playlists/"+id, "", f.session, "")
	f.check(t, v, "PlaylistDetail")
	if len(v.(map[string]any)["items"].([]any)) != 1 {
		t.Fatalf("duplicate insertion: %#v", v)
	}
	res, v = f.request(t, "PATCH", "/playlists/"+id, `{"description":"Changed"}`, f.session, "")
	if res.StatusCode != 200 {
		t.Fatalf("edit: %d %#v", res.StatusCode, v)
	}
	f.check(t, v, "Playlist")
	if v.(map[string]any)["name"] != "My queue" || v.(map[string]any)["description"] != "Changed" {
		t.Fatalf("incorrect partial edit: %#v", v)
	}
	res, v = f.request(t, "DELETE", "/playlists/"+id, "", f.session, "")
	if res.StatusCode != 204 {
		t.Fatalf("delete: %d %#v", res.StatusCode, v)
	}
	res, v = f.request(t, "GET", "/playlists/"+id, "", f.session, "")
	if res.StatusCode != 404 {
		t.Fatalf("deleted playlist still readable: %d %#v", res.StatusCode, v)
	}
}

func TestAPIRejectsUnsafeWritesAndRevokesSession(t *testing.T) {
	f := newFixture(t)
	const pin = `{"present":true}`
	for _, tc := range []struct {
		body, contentType, origin, site, session string
		status                                   int
		code                                     string
	}{
		{pin, "application/json", "", "", "", 401, "unauthenticated"},
		{pin, "application/json", "https://evil.example", "", f.session, 403, "origin_forbidden"},
		{pin, "application/json", "", "cross-site", f.session, 403, "origin_forbidden"},
		{pin, "text/plain", "", "", f.session, 415, "json_required"},
		{pin + ` {}`, "application/json", "", "", f.session, 400, "invalid_json"},
		{`{"present":true,"userId":"other"}`, "application/json", "", "", f.session, 400, "invalid_json"},
		{pin + strings.Repeat(" ", 32769-len(pin)), "application/json", "", "", f.session, 413, "body_too_large"},
	} {
		req := httptest.NewRequest("PUT", "http://example.com/api/v1/watch-later/pe_first", strings.NewReader(tc.body))
		req.Header.Set("Content-Type", tc.contentType)
		req.Header.Set("Origin", tc.origin)
		req.Header.Set("Sec-Fetch-Site", tc.site)
		if tc.session != "" {
			req.AddCookie(&http.Cookie{Name: "session_id", Value: tc.session})
		}
		res, v := f.serve(t, req)
		if res.StatusCode != tc.status || v.(map[string]any)["error"].(map[string]any)["code"] != tc.code {
			t.Errorf("%s %s %.50s: got %d %#v, want %d %s", tc.origin, tc.site, tc.body, res.StatusCode, v, tc.status, tc.code)
		}
	}
	for _, session := range []string{f.session, f.otherSession} {
		res, v := f.request(t, "GET", "/watch-later", "", session, "")
		if res.StatusCode != 200 || len(v.(map[string]any)["items"].([]any)) != 0 {
			t.Fatalf("rejected request changed watch later: %d %#v", res.StatusCode, v)
		}
	}
	res, v := f.request(t, "POST", "/logout", "", f.session, "")
	if res.StatusCode != 204 {
		t.Fatalf("logout: %d %#v", res.StatusCode, v)
	}
	res, v = f.request(t, "GET", "/watch-later", "", f.session, "")
	if res.StatusCode != 401 {
		t.Fatalf("revoked session accepted: %d %#v", res.StatusCode, v)
	}
}

package webapi

import (
	"database/sql"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/cufee/feedlr-yt/internal/api/youtube"
	"github.com/cufee/feedlr-yt/internal/api/youtube/auth"
	"github.com/cufee/feedlr-yt/internal/database/models"
	"github.com/cufee/feedlr-yt/internal/logic"
	"go.laravel.com/db"
)

func TestAPIPlaylistImportAndSyncMissingDestination(t *testing.T) {
	for _, tc := range []struct {
		name       string
		sync       bool
		deleteList bool
		status     int
		code       string
	}{
		{"import deleted", false, true, 404, "not_found"},
		{"sync deleted", true, true, 404, "not_found"},
		{"import remote failure", false, false, 502, "import_failed"},
		{"sync remote failure", true, false, 502, "sync_failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			var destination string
			transport := testTransport(func(r *http.Request) (*http.Response, error) {
				body := `{"items":[{"snippet":{"title":"Remote"}}]}`
				if strings.HasSuffix(r.URL.Path, "/playlistItems") {
					lists, err := f.db.GetUserPlaylists(r.Context(), "viewer")
					if err != nil || len(lists) != 1 {
						return nil, fmt.Errorf("expected one destination, got %d: %v", len(lists), err)
					}
					destination = lists[0].ID
					if !tc.deleteList {
						// A not-found error from the provider is not a missing destination.
						return nil, sql.ErrNoRows
					}
					if err := f.db.DeletePlaylist(r.Context(), destination); err != nil {
						return nil, err
					}
					body = `{"items":[]}`
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			yt, err := youtube.NewClientWithHTTPClient("test", &auth.Client{}, &http.Client{Transport: transport}, nil)
			if err != nil {
				t.Fatal(err)
			}
			f.api.library.YouTube = yt
			path, body := "/playlists/import", `{"url":"PL123456789"}`
			if tc.sync {
				p, err := f.api.library.CreateImportedPlaylist(t.Context(), "viewer", "Remote", "", "PL123456789")
				if err != nil {
					t.Fatal(err)
				}
				path, body = "/playlists/"+p.ID+"/sync", ""
			}
			res, data := f.request(t, "POST", path, body, f.session, "")
			if res.StatusCode != tc.status || destination == "" {
				t.Fatalf("expected %d after fetching items, got %d: %#v (destination %q)", tc.status, res.StatusCode, data, destination)
			}
			problem := data.(map[string]any)["error"].(map[string]any)
			if problem["code"] != tc.code {
				t.Fatalf("unexpected response: %d %#v", res.StatusCode, problem)
			}
			if tc.deleteList && problem["fields"] != nil {
				t.Fatalf("unexpected deleted destination error: %#v", problem)
			}
			if tc.code == "import_failed" {
				fields, _ := problem["fields"].(map[string]any)
				if fields["playlistId"] != destination {
					t.Fatalf("want retryable playlist %q: %#v", destination, problem)
				}
			}
		})
	}
}

func TestAPIPlaylistRouteAuthorization(t *testing.T) {
	f := newFixture(t)
	p := &models.Playlist{ID: "later", UserID: "viewer", Name: "Watch Later", Slug: logic.WatchLaterSlug, System: true}
	if err := f.db.CreatePlaylist(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	for _, route := range []struct{ method, suffix string }{
		{"GET", ""}, {"PATCH", ""}, {"DELETE", ""}, {"POST", "/sync"},
		{"POST", "/items"}, {"PUT", "/items/pe_first"}, {"POST", "/items/pe_first/move"},
	} {
		t.Run(route.method+route.suffix, func(t *testing.T) {
			check := func(id, session string, status int, code string) {
				t.Helper()
				res, data := f.request(t, route.method, "/playlists/"+id+route.suffix, "", session, "")
				if res.StatusCode != status {
					t.Fatalf("expected %d, got %d: %#v", status, res.StatusCode, data)
				}
				problem := data.(map[string]any)["error"].(map[string]any)
				if problem["code"] != code {
					t.Fatalf("unexpected playlist error: %#v", problem)
				}
			}
			check(p.ID, "", 401, "unauthenticated")
			check("missing", f.session, 404, "not_found")
			check(p.ID, f.otherSession, 404, "not_found")
			if route.method != "GET" {
				check(p.ID, f.session, 403, "system_playlist")
			}
		})
	}
	res, data := f.request(t, "GET", "/playlists/"+p.ID, "", f.session, "")
	if res.StatusCode != 200 || data.(map[string]any)["playlist"].(map[string]any)["system"] != true {
		t.Fatalf("owner cannot read system playlist: %d %#v", res.StatusCode, data)
	}
}

func TestAPIPlaylistProgressUsesWatchTime(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	playlist, err := f.api.library.CreateUserPlaylist(ctx, "viewer", "Watch time", "")
	if err != nil {
		t.Fatal(err)
	}
	assertPlaylistProgress(t, f, playlist.ID, 0)
	for _, id := range []string{"pe_first", "pe_second"} {
		if _, err := f.db.SetPlaylistMembership(ctx, playlist.UserID, playlist.ID, id, true); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.db.UpsertView(ctx, &models.View{UserID: "other", VideoID: "pe_first", Progress: 3600}); err != nil {
		t.Fatal(err)
	}
	assertPlaylistProgress(t, f, playlist.ID, 0)
	for _, step := range []struct {
		first, second int64
		body          string
		want          int
	}{
		{120, 1080, `{"progressSeconds":60}`, 5},
		{120, 1080, `{"completed":true}`, 10},
		{120, 1080, `{"progressSeconds":1000}`, 10},
		{120, 1080, `{"completed":false}`, 0},
		{120, 0, `{"progressSeconds":100}`, 83},
		{0, 120, `{"progressSeconds":1000}`, 0},
		{0, 0, `{"completed":true}`, 0},
	} {
		for id, duration := range map[string]int64{"pe_first": step.first, "pe_second": step.second} {
			if _, err := db.Table("videos").On(f.conn).WhereEq("id", id).Update(ctx, db.Values{"duration": duration}); err != nil {
				t.Fatal(err)
			}
		}
		res, value := f.request(t, http.MethodPatch, "/media/pe_first/state", step.body, f.session, "")
		if res.StatusCode != http.StatusNoContent {
			t.Fatalf("updating completion: %d %#v", res.StatusCode, value)
		}
		assertPlaylistProgress(t, f, playlist.ID, step.want)
	}
}

func assertPlaylistProgress(t *testing.T, f *fixture, playlistID string, want int) {
	t.Helper()
	res, value := f.request(t, http.MethodGet, "/playlists", "", f.session, "")
	if res.StatusCode != http.StatusOK {
		t.Fatalf("playlists: %d %#v", res.StatusCode, value)
	}
	f.check(t, value, "PlaylistList")
	items := value.(map[string]any)["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("expected one playlist, got %d", len(items))
	}
	if got := items[0].(map[string]any)["progressPercent"]; got != float64(want) {
		t.Errorf("playlist list progress: got %v, want %d", got, want)
	}
	res, value = f.request(t, http.MethodGet, "/playlists/"+playlistID, "", f.session, "")
	if res.StatusCode != http.StatusOK {
		t.Fatalf("playlist detail: %d %#v", res.StatusCode, value)
	}
	f.check(t, value, "PlaylistDetail")
	if got := value.(map[string]any)["playlist"].(map[string]any)["progressPercent"]; got != float64(want) {
		t.Errorf("playlist detail progress: got %v, want %d", got, want)
	}
}

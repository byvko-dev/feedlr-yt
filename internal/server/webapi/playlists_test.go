package webapi

import (
	"context"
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
	"github.com/cufee/feedlr-yt/internal/sessions"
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
			sc, err := sessions.New(f.db, nil)
			if err != nil {
				t.Fatal(err)
			}
			transport := testTransport(func(r *http.Request) (*http.Response, error) {
				body := `{"items":[{"snippet":{"title":"Remote"}}]}`
				if strings.HasSuffix(r.URL.Path, "/playlistItems") {
					if !tc.deleteList {
						// A not-found error from the provider is not a missing destination.
						return nil, sql.ErrNoRows
					}
					// Delete after creation/binding, before the empty remote page arrives.
					lists, err := f.db.GetUserPlaylists(r.Context(), "viewer")
					if err != nil || len(lists) != 1 {
						return nil, fmt.Errorf("expected one destination, got %d: %v", len(lists), err)
					}
					if err := f.db.DeletePlaylist(r.Context(), lists[0].ID); err != nil {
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
			library := &logic.Library{DB: f.db, YouTube: yt}
			f.app = apiApp(t, New(library, sc, nil, nil, nil))
			path, body := "/playlists/import", `{"url":"PL123456789"}`
			if tc.sync {
				p, err := library.CreateImportedPlaylist(t.Context(), "viewer", "Remote", "", "PL123456789")
				if err != nil {
					t.Fatal(err)
				}
				path, body = "/playlists/"+p.ID+"/sync", ""
			}
			res, data := f.request(t, "POST", path, body, f.session, "")
			if res.StatusCode != tc.status {
				t.Fatalf("expected %d, got %d: %#v", tc.status, res.StatusCode, data)
			}
			problem := data.(map[string]any)["error"].(map[string]any)
			if problem["code"] != tc.code {
				t.Fatalf("unexpected response: %d %#v", res.StatusCode, problem)
			}
			if tc.deleteList && (problem["fields"] != nil || problem["message"] != "This item is unavailable") {
				t.Fatalf("unexpected deleted destination error: %#v", problem)
			}
			if tc.code == "import_failed" {
				fields, _ := problem["fields"].(map[string]any)
				if fields["playlistId"] == nil {
					t.Fatalf("missing retryable playlist ID: %#v", problem)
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
			check := func(id, session string, status int, code, message string) {
				t.Helper()
				res, data := f.request(t, route.method, "/playlists/"+id+route.suffix, "", session, "")
				if res.StatusCode != status {
					t.Fatalf("expected %d, got %d: %#v", status, res.StatusCode, data)
				}
				problem := data.(map[string]any)["error"].(map[string]any)
				if problem["code"] != code || problem["message"] != message {
					t.Fatalf("unexpected playlist error: %#v", problem)
				}
			}
			check("missing", f.session, 404, "not_found", "This item is unavailable")
			check(p.ID, f.otherSession, 404, "not_found", "This playlist is unavailable")
			if route.method != "GET" {
				check(p.ID, f.session, 403, "system_playlist", "Use the dedicated Watch Later action for this playlist")
			}
		})
	}
	res, data := f.request(t, "GET", "/playlists/"+p.ID, "", f.session, "")
	if res.StatusCode != 200 || data.(map[string]any)["playlist"].(map[string]any)["system"] != true {
		t.Fatalf("owner cannot read system playlist: %d %#v", res.StatusCode, data)
	}
}

func TestAPIPlaylistProgressUsesWatchTime(t *testing.T) {
	for _, tc := range []struct {
		name      string
		durations []int64
		progress  []int64
		want      int
	}{
		{name: "partial_playback_is_weighted_by_duration", durations: []int64{120, 1080}, progress: []int64{30, 270}, want: 25},
		{name: "finishing_short_video_does_not_count_half_the_playlist", durations: []int64{120, 1080}, progress: []int64{120, 0}, want: 10},
		{name: "completion_buffer_does_not_inflate_watch_time", durations: []int64{120}, progress: []int64{100}, want: 83},
		{name: "progress_cannot_exceed_video_duration", durations: []int64{120, 1080}, progress: []int64{1000, 0}, want: 10},
		{name: "unknown_duration_is_excluded_from_both_totals", durations: []int64{0, 120}, progress: []int64{1000, 30}, want: 25},
		{name: "all_durations_unknown", durations: []int64{0, 0}, progress: []int64{1000, 30}},
		{name: "untouched_playlist", durations: []int64{120, 1080}, progress: []int64{0, 0}},
		{name: "empty_playlist"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			ctx := context.Background()
			library := &logic.Library{DB: f.db}
			playlist, err := library.CreateUserPlaylist(ctx, "viewer", "Watch time", "")
			if err != nil {
				t.Fatal(err)
			}
			for i, duration := range tc.durations {
				id := []string{"pe_first", "pe_second"}[i]
				video, err := f.db.GetVideoByID(ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				video.Duration = duration
				if err := f.db.UpsertVideos(ctx, video); err != nil {
					t.Fatal(err)
				}
				if _, err := f.db.SetPlaylistMembership(ctx, playlist.UserID, playlist.ID, id, true); err != nil {
					t.Fatal(err)
				}
				if tc.progress[i] > 0 {
					if err := f.db.UpsertView(ctx, &models.View{UserID: "viewer", VideoID: id, Progress: tc.progress[i]}); err != nil {
						t.Fatal(err)
					}
				}
				// Another viewer's completed playback must not affect this playlist.
				if err := f.db.UpsertView(ctx, &models.View{UserID: "other", VideoID: id, Progress: 100000}); err != nil {
					t.Fatal(err)
				}
			}
			assertPlaylistProgress(t, f, playlist.ID, tc.want)
		})
	}
}

func TestAPIPlaylistProgressHonorsManualCompletionAndReset(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	library := &logic.Library{DB: f.db}
	playlist, err := library.CreateUserPlaylist(ctx, "viewer", "Watch time", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"pe_first", "pe_second"} {
		if _, err := f.db.SetPlaylistMembership(ctx, playlist.UserID, playlist.ID, id, true); err != nil {
			t.Fatal(err)
		}
	}
	for _, step := range []struct {
		body string
		want int
	}{
		{body: `{"completed":true}`, want: 50},
		{body: `{"completed":false}`, want: 0},
	} {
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

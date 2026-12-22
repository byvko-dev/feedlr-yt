package webapi

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/aarondl/null/v9"
	"github.com/cufee/feedlr-yt/internal/database"
	"github.com/cufee/feedlr-yt/internal/database/models"
	"github.com/cufee/feedlr-yt/internal/logic"
)

func TestHistoryShowsTVCardOnlyForItsViewerAndSource(t *testing.T) {
	f := newFixture(t)
	for _, second := range []int{70, 35} {
		_, err := f.db.PatchViewState(t.Context(), "viewer", "abcdefghijk", database.ViewStatePatch{Progress: &second, DeferMissingTV: true})
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		source, session string
		want            int
	}{
		{"all", f.session, 1}, {"youtube", f.session, 1},
		{"podcasts", f.session, 0}, {"all", f.otherSession, 0},
	} {
		_, data := f.request(t, "GET", "/history?source="+tc.source, "", tc.session, "")
		f.check(t, data, "MediaList")
		items := data.(map[string]any)["items"].([]any)
		if len(items) != tc.want {
			t.Fatalf("%s: got %v cards, want %v", tc.source, len(items), tc.want)
		}
		for _, raw := range items {
			item := raw.(map[string]any)
			if item["id"] != "abcdefghijk" || item["progressSeconds"] != 35.0 || item["artworkUrl"] != "/api/videos/abcdefghijk/history-thumbnail" {
				t.Fatalf("unexpected TV card: %#v", item)
			}
		}
	}
}

func TestAPIFeedPrioritizesUnwatchedAcrossPlaybackAndReset(t *testing.T) {
	f := newFixture(t)
	assertFeed := func(session string, newIDs, watchedIDs []string) {
		t.Helper()
		res, value := f.request(t, "GET", "/feed", "", session, "")
		if res.StatusCode != 200 {
			t.Fatalf("feed: %d %#v", res.StatusCode, value)
		}
		f.check(t, value, "Feed")
		feed := value.(map[string]any)
		if feed["onboarding"] != (len(newIDs)+len(watchedIDs) == 0) {
			t.Fatalf("unexpected onboarding: %#v", feed["onboarding"])
		}
		for section, want := range map[string][]string{"new": newIDs, "watched": watchedIDs} {
			var got []string
			for _, raw := range feed[section].([]any) {
				item := raw.(map[string]any)
				if item["hidden"] != false || item["completed"] != (item["id"] == "pe_second") {
					t.Fatalf("%s contains an incorrectly classified item: %#v", section, item)
				}
				got = append(got, item["id"].(string))
			}
			if !slices.Equal(got, want) {
				t.Fatalf("%s items or publication order: got %v, want %v", section, got, want)
			}
		}
	}
	patch := func(id, body string) {
		t.Helper()
		res, value := f.request(t, "PATCH", "/media/"+id+"/state", body, f.session, "")
		if res.StatusCode != 204 {
			t.Fatalf("%s %s: %d %#v", id, body, res.StatusCode, value)
		}
	}
	patch("pe_first", `{"hidden":true}`)
	patch("pe_second", `{"completed":true}`)
	assertFeed(f.session, nil, []string{"pe_second"})

	// Keep the two fixture episodes newer than all 40 additions.
	var ids []string
	start := time.Now().Add(-time.Hour)
	for i := range 40 {
		id := fmt.Sprintf("feed-%03d", i)
		ids = append(ids, id)
		if err := f.db.UpsertVideos(t.Context(), &models.Video{
			ID: id, ChannelID: "show", Title: id, Type: "podcast_episode", Duration: 3600,
			MediaURL: null.StringFrom("https://example.test/" + id + ".mp3"), PublishedAt: start.Add(-time.Duration(i) * time.Minute),
		}); err != nil {
			t.Fatal(err)
		}
	}
	assertFeed(f.otherSession, nil, nil)
	assertFeed(f.session, ids[:24], nil)
	watched := append([]string{"pe_second"}, ids...)
	for i, id := range ids[:39] {
		if err := f.db.UpsertView(t.Context(), &models.View{UserID: "viewer", VideoID: id, Progress: 120}); err != nil {
			t.Fatal(err)
		}
		if i == 26 {
			// YouTube sync gets the full 36-item window, while the home grid gets 24.
			shared, err := logic.GetUserVideosProps(t.Context(), f.db, "viewer")
			if err != nil {
				t.Fatal(err)
			}
			if len(shared.New) != 13 || len(shared.Watched) != 23 {
				t.Fatalf("shared feed: got %d new and %d watched, want 13 and 23", len(shared.New), len(shared.Watched))
			}
			assertFeed(f.session, ids[27:], watched[:11])
		}
	}
	// The oldest episode outranks newer partially watched episodes even outside the first page.
	assertFeed(f.session, ids[39:], watched[:23])
	patch(ids[39], `{"progressSeconds":120}`)
	assertFeed(f.session, nil, watched[:24])
	patch(ids[39], `{"progressSeconds":0}`)
	assertFeed(f.session, ids[39:], watched[:23])
}

func TestAPIValidationReportsTheOffendingField(t *testing.T) {
	f := newFixture(t)
	for _, tc := range []struct{ method, path, body, field string }{
		{"GET", "/watch-later?offset=-1", "", "offset"},
		{"GET", "/history?limit=101", "", "limit"},
		{"GET", "/history?source=invalid", "", "source"},
		{"GET", "/search?source=all&q=shows", "", "source"},
		{"GET", "/search?q=ab+", "", "q"},
		{"PUT", "/watch-later/pe_first", `{}`, "present"},
		{"PUT", "/watch-later/pe_first", `{"present":null}`, "present"},
		{"PATCH", "/media/pe_first/state", `{"volume":101,"progressSeconds":-1}`, "progressSeconds"},
		{"PATCH", "/media/pe_first/state", `{"volume":101}`, "volume"},
		{"PATCH", "/media/pe_first/state", `{"progressSeconds":1,"completed":false}`, "completed"},
		{"PATCH", "/media/pe_first/state", `{"hidden":null}`, "state"},
		{"PATCH", "/settings", `{"sponsorBlock":{"categories":["sponsor","unknown"]}}`, "sponsorBlock.categories"},
		{"PATCH", "/subscriptions/show", `{"filter":"unknown"}`, "filter"},
		{"POST", "/subscriptions", `{"channelId":"show","feedUrl":"https://example.test/feed.xml"}`, "channelId"},
		{"POST", "/podcasts/open", `{"feedUrl":"file:///feed.xml"}`, "feedUrl"},
		{"POST", "/playlists", `{"name":"   "}`, "name"},
	} {
		res, value := f.request(t, tc.method, tc.path, tc.body, f.session, "")
		if res.StatusCode != 422 {
			t.Errorf("%s %s: %d %#v", tc.path, tc.body, res.StatusCode, value)
			continue
		}
		problem := value.(map[string]any)["error"].(map[string]any)
		fields, _ := problem["fields"].(map[string]any)
		message, _ := fields[tc.field].(string)
		if problem["code"] != "validation" || len(fields) != 1 || message == "" {
			t.Errorf("%s %s: want validation on %s, got %#v", tc.path, tc.body, tc.field, problem)
		}
	}
}

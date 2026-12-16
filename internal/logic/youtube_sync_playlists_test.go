package logic

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/aarondl/null/v9"
	"github.com/cufee/feedlr-yt/internal/database"
	"github.com/cufee/feedlr-yt/internal/database/models"
	"github.com/matryer/is"
	"google.golang.org/api/option"
	ytv3 "google.golang.org/api/youtube/v3"
)

type playlistSyncDB struct {
	database.Client
	playlists  []*models.Playlist
	watchLater *models.Playlist
	videoIDs   map[string][]string
	states     map[string]*models.YoutubeSyncTarget
	feedID     string
}

func (db *playlistSyncDB) GetUserPlaylists(context.Context, string) ([]*models.Playlist, error) {
	return db.playlists, nil
}

func (db *playlistSyncDB) GetPlaylistBySlug(context.Context, string, string) (*models.Playlist, error) {
	if db.watchLater == nil {
		return nil, sql.ErrNoRows
	}
	return db.watchLater, nil
}

func (db *playlistSyncDB) GetPlaylistExportVideoIDs(_ context.Context, playlist *models.Playlist) ([]string, error) {
	ids, exists := db.videoIDs[playlist.ID]
	if !exists {
		return nil, sql.ErrNoRows
	}
	return ids, nil
}

func (db *playlistSyncDB) ListYouTubeSyncTargets(context.Context, string) ([]*models.YoutubeSyncTarget, error) {
	var result []*models.YoutubeSyncTarget
	for _, state := range db.states {
		copy := *state
		result = append(result, &copy)
	}
	return result, nil
}

func (db *playlistSyncDB) UpsertYouTubeSyncTarget(_ context.Context, state *models.YoutubeSyncTarget) error {
	copy := *state
	db.states[state.SourceID] = &copy
	return nil
}

func (db *playlistSyncDB) UpdateYouTubeSyncPlaylistID(_ context.Context, _, id string) error {
	db.feedID = id
	return nil
}

type playlistSyncAPI struct {
	t           *testing.T
	playlists   map[string][]*ytv3.PlaylistItem
	metadata    map[string]*ytv3.Playlist
	writes      int
	serial      int
	pages       int
	failInsert  string
	missingOnce bool
	failPage    bool
}

func (api *playlistSyncAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	path := strings.TrimPrefix(r.URL.Path, "/youtube/v3")
	if r.Method != http.MethodGet {
		api.writes++
	}
	if path == "/playlists" {
		var p ytv3.Playlist
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
			api.t.Error(err)
		}
		if r.Method == http.MethodPost {
			api.serial++
			p.Id = fmt.Sprintf("export-%d", api.serial)
			api.playlists[p.Id] = nil
			if p.Status == nil || p.Status.PrivacyStatus != "private" {
				api.t.Error("export must be private")
			}
		}
		api.metadata[p.Id] = &p
		json.NewEncoder(w).Encode(p)
		return
	}
	if path != "/playlistItems" {
		api.t.Errorf("unexpected path %s", r.URL.Path)
		http.NotFound(w, r)
		return
	}
	if r.Method == http.MethodGet {
		id := r.URL.Query().Get("playlistId")
		items, ok := api.playlists[id]
		api.pages++
		if !ok || api.missingOnce {
			api.missingOnce = false
			http.Error(w, `{"error":{"code":404,"message":"missing","errors":[{"reason":"playlistNotFound"}]}}`, 404)
			return
		}
		start, _ := strconv.Atoi(r.URL.Query().Get("pageToken"))
		if start > 0 && api.failPage {
			http.Error(w, `{"error":{"code":500}}`, 500)
			return
		}
		end := min(start+50, len(items))
		result := ytv3.PlaylistItemListResponse{Items: items[start:end]}
		if end < len(items) {
			result.NextPageToken = strconv.Itoa(end)
		}
		json.NewEncoder(w).Encode(result)
		return
	}
	if r.Method == http.MethodDelete {
		id := r.URL.Query().Get("id")
		for playlist, items := range api.playlists {
			for i, item := range items {
				if item.Id == id {
					api.playlists[playlist] = slices.Delete(items, i, i+1)
					api.positions(playlist)
					w.WriteHeader(204)
					return
				}
			}
		}
		api.t.Errorf("unknown deleted item %s", id)
		return
	}
	// An omitted position would append, even when the client meant zero.
	item := ytv3.PlaylistItem{Snippet: &ytv3.PlaylistItemSnippet{Position: -1}}
	if err := json.NewDecoder(r.Body).Decode(&item); err != nil {
		api.t.Error(err)
	}
	if r.Method == http.MethodPost && item.Snippet.ResourceId.VideoId == api.failInsert {
		http.Error(w, `{"error":{"code":403,"message":"failed insert"}}`, 403)
		return
	}
	id := item.Snippet.PlaylistId
	items, ok := api.playlists[id]
	if !ok {
		api.t.Fatalf("unknown playlist %q", id)
	}
	if r.Method == http.MethodPut {
		i := slices.IndexFunc(items, func(v *ytv3.PlaylistItem) bool { return v.Id == item.Id })
		if i < 0 || items[i].Snippet.ResourceId.VideoId != item.Snippet.ResourceId.VideoId {
			api.t.Error("moved item does not match video")
			return
		}
		items = slices.Delete(items, i, i+1)
	} else {
		api.serial++
		item.Id = fmt.Sprintf("item-%d", api.serial)
	}
	position := int(item.Snippet.Position)
	if position < 0 || position > len(items) {
		api.t.Errorf("invalid position %d in %d items", position, len(items))
		http.Error(w, `{"error":{"code":400}}`, 400)
		return
	}
	api.playlists[id] = slices.Insert(items, position, &item)
	api.positions(id)
	json.NewEncoder(w).Encode(item)
}

func (api *playlistSyncAPI) positions(id string) {
	for i, item := range api.playlists[id] {
		item.Snippet.Position = int64(i)
	}
}

func newPlaylistSyncAPI(t *testing.T) (*playlistSyncAPI, *ytv3.Service) {
	t.Helper()
	api := &playlistSyncAPI{t: t, playlists: make(map[string][]*ytv3.PlaylistItem), metadata: make(map[string]*ytv3.Playlist)}
	service, err := ytv3.NewService(t.Context(), option.WithHTTPClient(&http.Client{Transport: youtubeTransport{api}}))
	if err != nil {
		t.Fatal(err)
	}
	return api, service
}

func (api *playlistSyncAPI) videos(id string) []string {
	api.t.Helper()
	items, ok := api.playlists[id]
	if !ok {
		api.t.Fatalf("missing playlist %q", id)
	}
	var ids []string
	for _, item := range items {
		if item.Snippet == nil || item.Snippet.ResourceId == nil {
			api.t.Fatalf("unavailable item %s left in %s", item.Id, id)
		}
		ids = append(ids, item.Snippet.ResourceId.VideoId)
	}
	return ids
}

func TestSyncAllPlaylistsConvergesWithinSharedBudget(t *testing.T) {
	api, service := newPlaylistSyncAPI(t)
	api.playlists["existing-feed"] = nil
	local := &models.Playlist{ID: "local", Name: "Learning"}
	var desired []string
	for i := range 65 {
		desired = append(desired, fmt.Sprintf("video-%02d", i))
	}
	db := &playlistSyncDB{
		playlists: []*models.Playlist{local, {
			ID: "import", Name: "Imported", YoutubePlaylistID: null.StringFrom("original"),
		}},
		watchLater: &models.Playlist{ID: "later", Name: "Watch Later", Slug: WatchLaterSlug, System: true},
		videoIDs: map[string][]string{
			"local":  slices.Clone(desired),
			"import": {"import-video"},
			"later":  {"later-video"},
		},
		states: make(map[string]*models.YoutubeSyncTarget),
	}
	s := &YouTubeSyncService{db: db, maxExpensiveCallsPerSync: 4}
	account := &models.YoutubeSyncAccount{ID: "account", UserID: "user", PlaylistID: null.StringFrom("existing-feed")}
	is := is.New(t)
	converge := func(feed ...string) {
		t.Helper()
		for range 30 {
			before := api.writes
			is.NoErr(s.syncPlaylists(t.Context(), service, account, feed))
			is.True(api.writes-before <= 4)
			if api.writes == before {
				return
			}
		}
		t.Fatal("playlists never reached a write-free sync")
	}
	converge("feed-video")
	is.Equal(len(db.states), 4)
	is.Equal(db.states["feed"].PlaylistID, "existing-feed")
	is.Equal(api.videos("existing-feed"), []string{"feed-video"})
	remote := db.states["playlist:local"].PlaylistID
	is.Equal(api.videos(remote), desired)
	is.Equal(api.videos(db.states["playlist:later"].PlaylistID), []string{"later-video"})
	is.Equal(api.videos(db.states["playlist:import"].PlaylistID), []string{"import-video"})
	_, imported := api.playlists["original"]
	is.True(!imported)
	is.Equal(len(api.metadata), 3)

	// Reordering an existing list and renaming it must converge without duplicates.
	slices.Reverse(db.videoIDs[local.ID])
	slices.Reverse(desired)
	local.Name = "Renamed"
	converge("feed-video")
	is.Equal(api.videos(remote), desired)
	is.Equal(api.metadata[remote].Snippet.Title, "Feedlr: Renamed")
	// Emptying a playlist removes all pages of remote items over multiple runs.
	db.videoIDs[local.ID] = nil
	converge()
	is.Equal(len(api.videos(remote)), 0)
	is.Equal(len(api.videos("existing-feed")), 0)
}

func TestSyncSkipsPlaylistsDeletedAfterEnumeration(t *testing.T) {
	api, service := newPlaylistSyncAPI(t)
	api.playlists["remote"] = nil
	db := &playlistSyncDB{
		playlists: []*models.Playlist{{ID: "new"}, {ID: "existing"}},
		videoIDs:  map[string][]string{"new": {"a"}, "existing": {"b"}},
		states: map[string]*models.YoutubeSyncTarget{
			"playlist:existing": {SourceID: "playlist:existing", PlaylistID: "remote"},
		},
	}
	s := &YouTubeSyncService{db: db}
	account := &models.YoutubeSyncAccount{ID: "account", UserID: "user"}
	sources, err := s.playlistSources(t.Context(), account, nil)
	is := is.New(t)
	is.NoErr(err)
	is.Equal(len(sources), 3)
	db.playlists = nil
	clear(db.videoIDs)
	budget := 4
	for _, source := range sources {
		if source.playlist != nil {
			is.NoErr(s.syncPlaylistSource(t.Context(), service, account, source, &budget))
		}
	}
	is.Equal(api.pages, 0)
	is.Equal(api.writes, 0)
	is.Equal(budget, 4)
}

func TestSyncPlaylistFailuresAndRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		is := is.New(t)
		api, service := newPlaylistSyncAPI(t)
		db := &playlistSyncDB{states: make(map[string]*models.YoutubeSyncTarget)}
		s := &YouTubeSyncService{db: db, maxExpensiveCallsPerSync: 1}
		account := &models.YoutubeSyncAccount{ID: "account", UserID: "user", PlaylistID: null.StringFrom("feed-id")}
		desired := []string{"a", "b", "c"}
		run := func() error { return s.syncPlaylists(t.Context(), service, account, desired) }

		api.playlists["feed-id"] = nil
		api.missingOnce = true
		is.NoErr(run())
		is.Equal(api.videos("feed-id"), []string{"a"})
		is.Equal(len(api.metadata), 0) // A transient 404 must not create a duplicate.
		delete(api.playlists, "feed-id")
		is.NoErr(run())
		is.Equal(api.writes, 2)
		is.Equal(db.states["feed"].PlaylistID, db.feedID)
		is.Equal(len(api.videos(db.feedID)), 0)

		// The first insert sticks. Stop at the second and charge both attempts.
		api.failInsert = "b"
		s.maxExpensiveCallsPerSync = 4
		budget := 4
		sources, err := s.playlistSources(t.Context(), account, desired)
		is.NoErr(err)
		err = s.syncPlaylistSource(t.Context(), service, account, sources[0], &budget)
		is.True(err != nil && strings.Contains(err.Error(), "failed insert"))
		is.Equal(budget, 2)
		is.Equal(api.writes, 4)
		is.Equal(api.videos(db.feedID), []string{"c"})
		api.failInsert = ""
		is.NoErr(run())
		is.Equal(api.videos(db.feedID), desired)
		is.Equal(api.writes, 6)
	})
}

func TestSyncPlaylistRepairsRemoteEdits(t *testing.T) {
	for _, tc := range []struct {
		name         string
		remote, want []string
	}{
		{"split budget", []string{"b", "x", "y"}, []string{"a", "b", "c"}},
		{"borrow unused delete", []string{"x"}, []string{"a", "b", "c"}},
		{"fill gap", []string{"a", "d"}, []string{"a", "b", "c", "d"}},
		{"append", []string{"a", "b"}, []string{"a", "b", "c", "d"}},
		{"duplicate and unavailable", []string{"", "b", "b", "c"}, []string{"a", "b", "c", "d"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api, service := newPlaylistSyncAPI(t)
			for i, id := range tc.remote {
				snippet := &ytv3.PlaylistItemSnippet{Position: int64(i)}
				if id != "" {
					snippet.ResourceId = &ytv3.ResourceId{VideoId: id}
				}
				api.playlists["remote"] = append(api.playlists["remote"], &ytv3.PlaylistItem{Id: strconv.Itoa(i), Snippet: snippet})
			}
			s := &YouTubeSyncService{db: &playlistSyncDB{states: make(map[string]*models.YoutubeSyncTarget)}, maxExpensiveCallsPerSync: 4}
			account := &models.YoutubeSyncAccount{PlaylistID: null.StringFrom("remote")}
			is := is.New(t)
			is.NoErr(s.syncPlaylists(t.Context(), service, account, []string{"a", "b", "c", "d"}))
			is.Equal(api.videos("remote"), tc.want)
		})
	}
}

func TestSyncPlaylistSkipsIncompleteRemoteAndGivesOtherSourcesATurn(t *testing.T) {
	api, service := newPlaylistSyncAPI(t)
	for i := range 55 {
		api.playlists["large"] = append(api.playlists["large"], &ytv3.PlaylistItem{Id: strconv.Itoa(i), Snippet: &ytv3.PlaylistItemSnippet{Position: int64(i)}})
	}
	api.failPage = true
	db := &playlistSyncDB{
		playlists: []*models.Playlist{{ID: "new", Name: "New"}},
		videoIDs:  map[string][]string{"new": {"first"}},
		states:    make(map[string]*models.YoutubeSyncTarget),
	}
	s := &YouTubeSyncService{db: db, maxExpensiveCallsPerSync: 2}
	account := &models.YoutubeSyncAccount{PlaylistID: null.StringFrom("large")}
	is := is.New(t)
	is.True(s.syncPlaylists(t.Context(), service, account, nil) != nil)
	is.Equal(len(api.playlists["large"]), 55)
	is.Equal(api.videos(db.states["playlist:new"].PlaylistID), []string{"first"})
	api.failPage = false
	db.playlists = append(db.playlists, &models.Playlist{ID: "later"})
	db.videoIDs["later"] = []string{"second"}
	is.NoErr(s.syncPlaylists(t.Context(), service, account, nil))
	is.Equal(api.videos(db.states["playlist:later"].PlaylistID), []string{"second"})
	is.Equal(len(api.playlists["large"]), 55)
	is.NoErr(s.syncPlaylists(t.Context(), service, account, nil))
	is.Equal(len(api.playlists["large"]), 53)
}

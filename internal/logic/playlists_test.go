package logic

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/aarondl/null/v9"
	"github.com/cufee/feedlr-yt/internal/api/youtube"
	"github.com/cufee/feedlr-yt/internal/api/youtube/core"
	"github.com/cufee/feedlr-yt/internal/database"
	"github.com/cufee/feedlr-yt/internal/database/dbtest"
	"github.com/cufee/feedlr-yt/internal/database/models"
	"github.com/cufee/feedlr-yt/tests/mock"
	"github.com/matryer/is"
	"go.laravel.com/db"
	"go.laravel.com/db/postgres"
	"go.laravel.com/model"
)

func TestPlaylistSummariesAndMembershipBatchOwnedPlaylists(t *testing.T) {
	is := is.New(t)
	ctx := t.Context()
	queries := 0
	conn, err := db.Open(db.Config{
		URL:      dbtest.URL(t),
		Listener: func(context.Context, db.ExecutedQuery) { queries++ },
	}, postgres.Driver)
	is.NoErr(err)
	t.Cleanup(func() { conn.Close() })
	c := database.New(conn)
	library := &Library{DB: c}
	for _, id := range []string{"viewer", "other"} {
		_, err := c.CreateUser(ctx, id, id)
		is.NoErr(err)
	}
	is.NoErr(c.UpsertChannel(ctx, &models.Channel{ID: "channel"}))
	for _, id := range []string{"shared", "visible"} {
		is.NoErr(c.UpsertVideos(ctx, &models.Video{ID: id, ChannelID: "channel", Type: "video", Duration: 100}))
	}
	is.NoErr(c.UpsertView(ctx, &models.View{UserID: "viewer", VideoID: "shared", Progress: 50, Hidden: null.BoolFrom(true)}))
	is.NoErr(c.UpsertView(ctx, &models.View{UserID: "other", VideoID: "shared", Progress: 90}))
	two := &models.Playlist{ID: "two", UserID: "viewer", Slug: "two", UpdatedAt: time.Unix(200, 0)}
	for _, playlist := range []*models.Playlist{
		two,
		{ID: "one", UserID: "viewer", Slug: "one", UpdatedAt: time.Unix(100, 0)},
		{ID: "other", UserID: "other", Slug: "one"},
		database.NewWatchLaterPlaylist("viewer"),
	} {
		is.NoErr(c.CreatePlaylist(ctx, playlist))
		// Seed positions without changing the playlists' updated_at ordering.
		is.NoErr(model.Create(conn.Context(ctx), &models.PlaylistItem{
			ID: playlist.ID + "-shared", PlaylistID: playlist.ID, VideoID: "shared", Position: 1,
		}))
	}
	is.NoErr(model.Create(conn.Context(ctx), &models.PlaylistItem{
		ID: "two-visible", PlaylistID: two.ID, VideoID: "visible", Position: 0,
	}))

	queries = 0
	playlists, err := c.GetPlaylistSummaries(ctx, "viewer")
	is.NoErr(err)
	is.Equal(queries, 1)
	is.Equal(len(playlists), 2)
	is.Equal(playlists[0].ID, "two")
	is.Equal(playlists[0].ThumbnailVideoID, "visible")
	is.Equal(playlists[0].VideoCount, 2)
	is.Equal(playlists[0].Progress, 25)
	is.Equal(playlists[1].ID, "one")
	is.Equal(playlists[1].Progress, 50)

	queries = 0
	membership, err := c.GetVideoPlaylistIDs(ctx, "viewer", "shared")
	is.NoErr(err)
	is.Equal(queries, 1)
	is.Equal(membership, []string{"one", "two"})

	queries = 0
	page, err := library.GetPlaylistPageProps(ctx, two)
	is.NoErr(err)
	is.Equal(queries, 4) // items, videos, channels, views; no second playlist lookup
	is.Equal(page.Playlist, playlists[0])
	is.Equal(len(page.Videos), 1)
	is.Equal(page.Videos[0].ID, "visible")
	is.Equal(page.Videos[0].Channel.ID, "channel")
}

type playlistTransport func(*http.Request) (*http.Response, error)

func (f playlistTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestRestrictedMetadataStaysInPlaylistsAndHistoryOnly(t *testing.T) {
	is, ctx := is.New(t), t.Context()
	db, err := database.NewPostgresClient(dbtest.URL(t))
	is.NoErr(err)
	defer db.Close()
	_, err = db.CreateUser(ctx, "viewer", "viewer")
	is.NoErr(err)
	is.NoErr(db.UpsertChannel(ctx, &models.Channel{ID: cacheTestChannelID, Title: "Channel", Thumbnail: "avatar", UploadsPlaylistID: uploadsID}))
	public := false
	shortLookups := 0
	metadata := mock.Metadata{GetVideo: func(_ context.Context, id string) (core.Video, error) {
		v := core.Video{ID: id, Title: "Public title", ChannelID: cacheTestChannelID}
		switch id {
		case "age00000000":
			v.Availability.Status = "LOGIN_REQUIRED"
			v.Availability.Reason = "Sign in to confirm your age"
		case "check000000":
			v.Availability.Status = "CONTENT_CHECK_REQUIRED"
		case "short000000":
			shortLookups++
			v.Availability.Status = "OK"
			v.ContentKind.Kind = "short"
		case "missing0000":
			v.Availability.Status = "OK"
			v.Title = ""
		case "members0000", "members0001":
			v.Availability.Status = "UNPLAYABLE"
			if public {
				v.Availability.Status = "OK"
				v.ContentKind.Kind = "video"
			} else if id == "members0001" {
				v.Title, v.ChannelID = "", ""
			}
		}
		return v, nil
	}}
	published := time.Now().UTC().Add(-7 * 24 * time.Hour).Format(time.RFC3339)
	h := &http.Client{Transport: mock.Transport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Query().Get("playlistId") == uploadsID {
			return mock.Response(200, fmt.Sprintf(`{"items":[
				{"snippet":{"publishedAt":%q,"resourceId":{"videoId":"short000000"}}},
				{"snippet":{"publishedAt":%q,"title":"Incomplete","resourceId":{"videoId":"missing0000"}}},
				{"snippet":{"publishedAt":%q,"resourceId":{"videoId":"members0000"}}},
				{"snippet":{"publishedAt":%q,"title":"Early access","resourceId":{"videoId":"members0001"}}}
			]}`, time.Now().Format(time.RFC3339), published, published, published)), nil
		}
		return mock.Response(200, `{"items":[{"snippet":{"resourceId":{"videoId":"age00000000"}}},{"snippet":{"resourceId":{"videoId":"check000000"}}}]}`), nil
	})}
	yt, err := youtube.NewClientWithHTTPClient("key", metadata, h, nil)
	is.NoErr(err)
	l := &Library{DB: db, YouTube: yt}
	playlist, err := l.CreateImportedPlaylist(ctx, "viewer", "Playlist", "", "remote")
	is.NoErr(err)
	added, err := l.SyncYouTubePlaylist(ctx, playlist)
	is.NoErr(err)
	is.Equal(added, 2)
	_, err = db.PatchViewState(ctx, "viewer", "members0000", database.ViewStatePatch{Progress: new(57), DeferMissingTV: true})
	is.NoErr(err)
	m := newTVMetadataImporter(db, yt)
	defer m.shutdown()
	m.dispatch()
	m.tasks.Wait()
	views, err := db.GetRecentUserViews(ctx, "viewer", "youtube", 1, 0)
	is.NoErr(err)
	is.Equal(len(views), 1)
	is.True(views[0].Video != nil && views[0].Video.Title == "Public title" && views[0].Progress == 57)
	page, err := l.GetChannelPageProps(ctx, "viewer", cacheTestChannelID)
	is.NoErr(err)
	is.Equal(len(page.Videos), 0)
	ids, err := db.GetCachedVideoIDs(ctx, cacheTestChannelID, 24)
	is.NoErr(err)
	is.Equal(len(ids), 0)
	updated, err := l.RefreshChannelFeed(ctx, cacheTestChannelID)
	is.NoErr(err)
	is.True(!updated.IsZero())
	rechecked, err := db.GetVideoByID(ctx, "members0000")
	is.NoErr(err)
	is.Equal(rechecked.PublishedAt.UTC().Format(time.RFC3339), published)
	is.True(rechecked.UpdatedAt.Equal(views[0].Video.UpdatedAt))
	incomplete, err := db.GetVideoByID(ctx, "missing0000")
	is.NoErr(err)
	is.Equal(incomplete.Type, "failed")
	is.Equal(incomplete.Title, "Incomplete")
	page, err = l.GetChannelPageProps(ctx, "viewer", cacheTestChannelID)
	is.NoErr(err)
	is.Equal(len(page.Videos), 0)
	public = true
	imports, err := l.CacheChannelVideos(ctx, 3, cacheTestChannelID)
	is.NoErr(err)
	is.Equal(shortLookups, 1)
	is.Equal(len(imports), 2)
	is.Equal(imports[0].ID, "members0000")
	is.Equal(imports[1].ID, "members0001")
	for _, video := range imports {
		is.Equal(video.Type, "video")
		is.Equal(video.Title, "Public title")
	}
}

func TestSyncYouTubePlaylistPreservesEditsDuringFetch(t *testing.T) {
	is := is.New(t)
	db, err := database.NewPostgresClient(dbtest.URL(t))
	is.NoErr(err)
	t.Cleanup(func() { db.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	user, err := db.CreateUser(ctx, "viewer", "viewer")
	is.NoErr(err)
	is.NoErr(db.UpsertChannel(ctx, &models.Channel{ID: "channel"}))
	for _, id := range []string{"manual", "shared", "first", "second"} {
		is.NoErr(db.UpsertVideos(ctx, &models.Video{ID: id, ChannelID: "channel", Type: "video"}))
	}
	library := &Library{DB: db}
	playlist, err := library.CreateImportedPlaylist(ctx, user.ID, "Original", "", "remote")
	is.NoErr(err)
	httpClient := &http.Client{Transport: playlistTransport(func(r *http.Request) (*http.Response, error) {
		// Commit manual edits after sync read the playlist, before the remote IDs arrive.
		for _, id := range []string{"manual", "shared"} {
			if _, err := db.SetPlaylistMembership(ctx, user.ID, playlist.ID, id, true); err != nil {
				return nil, err
			}
		}
		edited := *playlist
		edited.Name, edited.Description = "Edited", "New description"
		if err := db.UpdatePlaylist(ctx, &edited); err != nil {
			return nil, err
		}
		body := `{"items":[
			{"snippet":{"resourceId":{"videoId":"first"}}},
			{"snippet":{"resourceId":{"videoId":"shared"}}},
			{"snippet":{"resourceId":{"videoId":"first"}}},
			{"snippet":{"resourceId":{"videoId":"second"}}}
		]}`
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	library.YouTube, err = youtube.NewClientWithHTTPClient("test", mock.Metadata{}, httpClient, nil)
	is.NoErr(err)

	added, err := library.SyncYouTubePlaylist(ctx, playlist)
	is.NoErr(err)
	is.Equal(added, 2)
	items, err := db.GetPlaylistItems(ctx, playlist.ID)
	is.NoErr(err)
	want := []string{"manual", "shared", "first", "second"}
	is.Equal(len(items), len(want))
	for i, id := range want {
		is.Equal(items[i].VideoID, id)
		is.Equal(items[i].Position, int64(i))
	}
	updated, err := db.GetPlaylistBySlug(ctx, user.ID, playlist.Slug)
	is.NoErr(err)
	is.True(playlist.UpdatedAt.Equal(updated.UpdatedAt))
	is.Equal(playlist.Name, updated.Name)
	is.Equal(playlist.Description, updated.Description)
	is.Equal(updated.Name, "Edited")
	is.Equal(updated.Description, "New description")
}

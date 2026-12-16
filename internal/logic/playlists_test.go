package logic

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/cufee/feedlr-yt/internal/api/youtube"
	"github.com/cufee/feedlr-yt/internal/api/youtube/auth"
	"github.com/cufee/feedlr-yt/internal/database"
	"github.com/cufee/feedlr-yt/internal/database/dbtest"
	"github.com/cufee/feedlr-yt/internal/database/models"
	"github.com/matryer/is"
)

type playlistTransport func(*http.Request) (*http.Response, error)

func (f playlistTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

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
		if err := library.UpdateUserPlaylist(ctx, user.ID, playlist.ID, "Edited", "New description"); err != nil {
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
	library.YouTube, err = youtube.NewClientWithHTTPClient("test", &auth.Client{}, httpClient, nil)
	is.NoErr(err)

	added, err := library.SyncYouTubePlaylist(ctx, user.ID, playlist.ID)
	is.NoErr(err)
	is.Equal(added, 2)
	items, err := db.GetPlaylistItems(ctx, playlist.ID, database.PlaylistItem.OrderByPosition())
	is.NoErr(err)
	want := []string{"manual", "shared", "first", "second"}
	is.Equal(len(items), len(want))
	for i, id := range want {
		is.Equal(items[i].VideoID, id)
		is.Equal(items[i].Position, int64(i))
	}
	updated, err := db.GetPlaylistByID(ctx, playlist.ID)
	is.NoErr(err)
	is.Equal(updated.Name, "Edited")
	is.Equal(updated.Description, "New description")
}

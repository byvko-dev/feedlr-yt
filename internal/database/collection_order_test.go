package database

import (
	"testing"

	"github.com/cufee/feedlr-yt/internal/database/models"
	"github.com/matryer/is"
)

func TestCollectionOrderingKeepsNewestFirstAndStablePages(t *testing.T) {
	is, ctx := is.New(t), t.Context()
	c := podcastProcessingFixture(t, 4)[0]
	_, err := c.CreateUser(ctx, "viewer", "viewer")
	is.NoErr(err)
	for _, row := range []struct{ id, sortID, stamp string }{
		{"episode-0", "z", "2024-01-01"},
		{"episode-1", "b", "2024-01-03"},
		{"episode-2", "c", "2024-01-03"},
		{"episode-3", "a", "2024-01-02"},
	} {
		_, err := c.PatchViewState(ctx, "viewer", row.id, ViewStatePatch{Progress: new(10)})
		is.NoErr(err)
		_, err = c.conn.Exec(ctx, "UPDATE views SET id=?,updated_at=? WHERE video_id=?", row.sortID, row.stamp, row.id)
		is.NoErr(err)
		_, err = c.SetWatchLaterMembership(ctx, "viewer", row.id, true)
		is.NoErr(err)
		_, err = c.conn.Exec(ctx, "UPDATE playlist_items SET id=?,created_at=? WHERE video_id=?", row.sortID, row.stamp, row.id)
		is.NoErr(err)
	}
	want := []string{"episode-2", "episode-1", "episode-3", "episode-0"}
	views, err := c.GetUserViews(ctx, "viewer")
	is.NoErr(err)
	var ids []string
	for _, view := range views {
		ids = append(ids, view.VideoID)
	}
	is.Equal(ids, want)
	pl, err := c.GetPlaylistBySlug(ctx, "viewer", "watch-later")
	is.NoErr(err)
	for offset, id := range want {
		rows, err := c.GetWatchLaterItems(ctx, pl.ID, 1, offset)
		is.NoErr(err)
		is.Equal(len(rows), 1)
		is.Equal(rows[0].Video.Channel.ID, "podcast")
		is.Equal(rows[0].VideoID, id)
	}

	// Only an existing playlist may clear its remote copy with an empty export.
	exported, err := c.GetPlaylistExportVideoIDs(ctx, pl)
	is.NoErr(err)
	is.Equal(len(exported), 0)
	_, err = c.conn.Exec(ctx, `UPDATE videos SET type='video', media_url=NULL, private=(id='episode-3') WHERE id <> 'episode-1'`)
	is.NoErr(err)
	exported, err = c.GetPlaylistExportVideoIDs(ctx, pl)
	is.NoErr(err)
	is.Equal(exported, []string{"episode-2", "episode-0"})
	for source, id := range map[string]string{"all": "episode-2", "podcasts": "episode-1", "youtube": "episode-2"} {
		page, err := c.GetRecentUserViews(ctx, "viewer", source, 1, 0)
		is.NoErr(err)
		is.True(len(page) == 1 && page[0].VideoID == id)
	}
	page, err := c.GetRecentUserViews(ctx, "viewer", "youtube", 1, 1)
	is.NoErr(err)
	is.True(len(page) == 1 && page[0].VideoID == "episode-3")
	_, err = c.GetPlaylistExportVideoIDs(ctx, &models.Playlist{ID: pl.ID, UserID: "other"})
	is.True(IsErrNotFound(err))
	is.NoErr(c.DeletePlaylist(ctx, pl.ID))
	_, err = c.GetPlaylistExportVideoIDs(ctx, pl)
	is.True(IsErrNotFound(err))
}

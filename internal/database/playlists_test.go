package database

import (
	"testing"

	"github.com/aarondl/null/v9"
	"github.com/cufee/feedlr-yt/internal/database/models"
	"github.com/matryer/is"
)

func TestPlaylistImportResumesWithoutLosingLocalEdits(t *testing.T) {
	is, ctx := is.New(t), t.Context()
	clients := podcastProcessingFixture(t, 3)
	c, peer := clients[0], clients[1]
	for _, user := range []string{"viewer", "other"} {
		_, err := c.CreateUser(ctx, user, user)
		is.NoErr(err)
	}
	pl := &models.Playlist{UserID: "viewer", Slug: "queue", Name: "Queue"}
	is.NoErr(c.CreatePlaylist(ctx, pl))
	added, err := c.AppendImportedPlaylistItems(ctx, pl, []string{"episode-1"}, false)
	is.NoErr(err)
	is.Equal(added, 1)
	_, err = peer.SetPlaylistMembership(ctx, "other", pl.ID, "episode-1", false)
	is.True(IsErrNotFound(err))
	is.NoErr(peer.UpdatePlaylist(ctx, &models.Playlist{ID: pl.ID, Name: "Renamed"}))
	added, err = c.AppendImportedPlaylistItems(ctx, pl, []string{"episode-2", "episode-1", "episode-0"}, true)
	is.NoErr(err)
	is.Equal(added, 2)
	is.Equal(pl.Name, "Renamed")
	items, err := peer.GetPlaylistItems(ctx, pl.ID)
	is.NoErr(err)
	is.Equal(len(items), 3)
	for i, id := range []string{"episode-1", "episode-2", "episode-0"} {
		is.Equal(items[i].Position, int64(i))
		is.Equal(items[i].Video.ID, id)
		is.Equal(items[i].Video.Channel.ID, "podcast")
	}
}

func TestPlaylistCleanupAppliesEachPlaylistsTTL(t *testing.T) {
	is := is.New(t)
	c := podcastProcessingFixture(t, 1)[0]
	ctx := t.Context()
	_, err := c.CreateUser(ctx, "viewer", "viewer")
	is.NoErr(err)
	for _, playlist := range []*models.Playlist{
		{ID: "short", UserID: "viewer", Slug: "short", TTLDays: null.Int64From(1)},
		{ID: "long", UserID: "viewer", Slug: "long", TTLDays: null.Int64From(30)},
		{ID: "keep", UserID: "viewer", Slug: "keep"},
	} {
		is.NoErr(c.CreatePlaylist(ctx, playlist))
		_, err := c.SetPlaylistMembership(ctx, playlist.UserID, playlist.ID, "episode-0", true)
		is.NoErr(err)
	}
	_, err = c.conn.Exec(ctx, `UPDATE playlist_items SET created_at = now() - interval '2 days'`)
	is.NoErr(err)
	deleted, err := c.CleanupExpiredPlaylistItems(ctx)
	is.NoErr(err)
	is.Equal(deleted, int64(1))
	remaining, err := c.GetVideoPlaylistIDs(ctx, "viewer", "episode-0")
	is.NoErr(err)
	is.Equal(remaining, []string{"keep", "long"})
}

func TestPlaylistAppendRollsBackTrimOnFailure(t *testing.T) {
	is := is.New(t)
	c := podcastProcessingFixture(t, 3)[0]
	ctx := t.Context()
	user, err := c.CreateUser(ctx, "viewer", "viewer")
	is.NoErr(err)
	playlist := &models.Playlist{UserID: user.ID, Slug: "queue", Name: "Queue", MaxSize: null.Int64From(2)}
	is.NoErr(c.CreatePlaylist(ctx, playlist))
	_, err = c.SetPlaylistMembership(ctx, user.ID, playlist.ID, "episode-0", true)
	is.NoErr(err)
	_, err = c.conn.Exec(ctx, `UPDATE playlist_items SET position = 5, created_at = now() - interval '1 day' WHERE playlist_id = ?`, playlist.ID)
	is.NoErr(err)
	_, err = c.SetPlaylistMembership(ctx, user.ID, playlist.ID, "episode-1", true)
	is.NoErr(err)

	// Repeating the oldest item at capacity must not evict or reposition it.
	affected, err := c.SetPlaylistMembership(ctx, user.ID, playlist.ID, "episode-0", true)
	is.NoErr(err)
	is.Equal(affected, []string{"episode-0"})

	// Missing videos fail before trimming, so reject an existing video at INSERT.
	_, err = c.conn.Exec(ctx, `ALTER TABLE playlist_items ADD CONSTRAINT reject_episode CHECK (video_id <> 'episode-2')`)
	is.NoErr(err)
	_, err = c.SetPlaylistMembership(ctx, user.ID, playlist.ID, "episode-2", true)
	requireConstraint(t, err, "reject_episode")
	items, err := c.GetPlaylistItems(ctx, playlist.ID)
	is.NoErr(err)
	is.True(len(items) == 2)
	is.True(items[0].VideoID == "episode-0" && items[0].Position == 5)
	is.True(items[1].VideoID == "episode-1" && items[1].Position == 6)

	_, err = c.conn.Exec(ctx, `ALTER TABLE playlist_items DROP CONSTRAINT reject_episode`)
	is.NoErr(err)
	affected, err = c.SetPlaylistMembership(ctx, user.ID, playlist.ID, "episode-2", true)
	is.NoErr(err)
	is.Equal(affected, []string{"episode-2", "episode-0"})
	items, err = c.GetPlaylistItems(ctx, playlist.ID)
	is.NoErr(err)
	is.True(len(items) == 2)
	is.True(items[0].VideoID == "episode-1" && items[0].Position == 6)
	is.True(items[1].VideoID == "episode-2" && items[1].Position == 7)
}

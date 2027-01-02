package database

import (
	"testing"

	"github.com/aarondl/null/v9"
	"github.com/cufee/feedlr-yt/internal/database/models"
	"github.com/matryer/is"
)

func TestDesiredMembershipIsAtomicAcrossConnectionsAndDoesNotEvictOnRepeat(t *testing.T) {
	is, ctx := is.New(t), t.Context()
	clients := podcastProcessingFixture(t, 3)
	c := clients[0]
	_, err := c.CreateUser(ctx, "viewer", "viewer")
	is.NoErr(err)
	pl := NewWatchLaterPlaylist("viewer")
	pl.MaxSize = null.Int64From(2)
	is.NoErr(c.CreatePlaylist(ctx, pl))
	is.NoErr(c.UpdatePlaylist(ctx, &models.Playlist{ID: pl.ID, Name: "Later"}))
	renamed, err := c.GetPlaylistBySlug(ctx, "viewer", "watch-later")
	is.NoErr(err)
	is.True(renamed.Name == "Later" && renamed.System && renamed.TTLDays == null.Int64From(30))
	_, err = c.SetWatchLaterMembership(ctx, "viewer", "episode-0", true)
	is.NoErr(err)
	_, err = c.conn.Exec(ctx, `UPDATE playlist_items SET created_at = now() - interval '1 day'`)
	is.NoErr(err)

	// Race on an absent item first, then repeat at capacity.
	for range 2 {
		changes := concurrently(t, 2, func(i int) ([]string, error) {
			return clients[i].SetWatchLaterMembership(ctx, "viewer", "episode-1", true)
		})
		is.Equal(changes, [][]string{{"episode-1"}, {"episode-1"}})
	}
	affected, err := c.SetWatchLaterMembership(ctx, "viewer", "episode-2", true)
	is.NoErr(err)
	is.Equal(affected, []string{"episode-2", "episode-0"})
	_, err = c.SetPlaylistMembership(ctx, "viewer", pl.ID, "episode-2", false)
	is.True(IsErrNotFound(err)) // system playlist
	items, err := c.GetPlaylistItems(ctx, pl.ID)
	is.NoErr(err)
	is.Equal(len(items), 2)
	is.Equal(items[0].VideoID, "episode-1")
	is.Equal(items[1].VideoID, "episode-2")
	_, err = c.SetWatchLaterMembership(ctx, "viewer", "episode-2", false)
	is.NoErr(err)
	remaining, err := clients[1].GetPlaylistVideoIDs(ctx, pl.ID)
	is.NoErr(err)
	is.Equal(remaining, []string{"episode-1"})
}

func TestPatchViewPreservesConcurrentVisibilityAndRemovesCompletedWatchLater(t *testing.T) {
	is, ctx := is.New(t), t.Context()
	clients := podcastProcessingFixture(t, 1)
	c := clients[0]
	_, err := c.conn.Exec(ctx, "UPDATE videos SET duration=3600 WHERE id='episode-0'")
	is.NoErr(err)
	for _, user := range []string{"viewer", "other"} {
		_, err := c.CreateUser(ctx, user, user)
		is.NoErr(err)
		_, err = c.SetWatchLaterMembership(ctx, user, "episode-0", true)
		is.NoErr(err)
	}
	patches := []ViewStatePatch{{Hidden: new(true)}, {Progress: new(42)}}
	concurrently(t, 2, func(i int) (ViewState, error) {
		return clients[i].PatchViewState(ctx, "viewer", "episode-0", patches[i])
	})
	views, err := c.GetUserViews(ctx, "viewer", "episode-0")
	is.NoErr(err)
	is.Equal(len(views), 1)
	is.Equal(views[0].Hidden, null.BoolFrom(true))
	is.Equal(views[0].Progress, int64(42))
	checkSaved := func(user string, count int) {
		pl, err := c.GetPlaylistBySlug(ctx, user, "watch-later")
		is.NoErr(err)
		ids, err := c.GetPlaylistVideoIDs(ctx, pl.ID)
		is.NoErr(err)
		is.Equal(len(ids), count)
	}
	checkSaved("viewer", 1)
	state, err := clients[1].PatchViewState(ctx, "viewer", "episode-0", ViewStatePatch{Progress: new(3300)})
	is.NoErr(err)
	is.Equal(state, ViewState{Progress: 3300, Hidden: true})
	checkSaved("viewer", 0)
	checkSaved("other", 1)
}

func TestSettingsPatchPreservesUnrelatedAndConcurrentFields(t *testing.T) {
	is, ctx := is.New(t), t.Context()
	clients := newTestClients(t, 2)
	_, err := clients[0].CreateUser(ctx, "viewer", "viewer")
	is.NoErr(err)
	defaults := []byte(`{
		"PlayerVolume":100, "FuturePreference":"preserved",
		"SponsorBlock":{"SponsorBlockEnabled":true,"SelectedSponsorBlockCategories":["sponsor"],"FutureID":9007199254740993},
		"PodcastSegments":{"Enabled":null,"SelectedCategories":["intro"],"FutureField":null}
	}`)
	initial := concurrently(t, 2, func(i int) (*models.Setting, error) {
		return clients[i].GetOrCreateUserSettings(ctx, "viewer", defaults)
	})
	is.Equal(initial[0].ID, initial[1].ID)
	patches := []SettingsPatch{
		{Volume: new(0), SponsorEnabled: new(false), TogglePodcastEnabled: true},
		{SponsorCategories: &[]string{"selfpromo"}, TVSkipDisabled: new(true), PodcastCategories: &[]string{}},
	}
	concurrently(t, 2, func(i int) (struct{}, error) {
		return struct{}{}, clients[i].PatchUserSettings(ctx, "viewer", patches[i])
	})
	got, err := clients[0].GetOrCreateUserSettings(ctx, "viewer", defaults)
	is.NoErr(err)
	is.Equal(got.ID, initial[0].ID)
	is.True(got.CreatedAt.Equal(initial[0].CreatedAt) && got.UpdatedAt.Equal(initial[0].UpdatedAt))
	const want = `{
		"PlayerVolume":0, "FuturePreference":"preserved",
		"SponsorBlock":{"SponsorBlockEnabled":false,"SelectedSponsorBlockCategories":["selfpromo"],"TVSkipDisabled":true,"FutureID":9007199254740993},
		"PodcastSegments":{"Enabled":false,"SelectedCategories":[],"FutureField":null}
	}`
	var matches bool
	is.NoErr(clients[0].conn.SelectOneInto(ctx, &matches, `SELECT ?::jsonb = ?::jsonb`, string(got.Data), want))
	if !matches {
		t.Fatalf("got settings %s, want %s", got.Data, want)
	}
}

func TestConcurrentPlaylistMovesKeepEveryPositionUnique(t *testing.T) {
	is, ctx := is.New(t), t.Context()
	clients := podcastProcessingFixture(t, 3)
	c := clients[0]
	_, err := c.CreateUser(ctx, "viewer", "viewer")
	is.NoErr(err)
	pl := &models.Playlist{UserID: "viewer", Slug: "queue"}
	is.NoErr(c.CreatePlaylist(ctx, pl))
	ids := []string{"episode-0", "episode-1", "episode-2"}
	_, err = c.AppendImportedPlaylistItems(ctx, pl, ids, true)
	is.NoErr(err)
	// Two moves of the same item must both take effect in either serialization.
	for _, move := range []struct {
		direction string
		want      []string
	}{{"down", []string{ids[1], ids[2], ids[0]}}, {"up", ids}} {
		concurrently(t, 2, func(i int) (struct{}, error) {
			return struct{}{}, clients[i].SwapPlaylistItemPositions(ctx, pl.ID, ids[0], move.direction)
		})
		items, err := c.GetPlaylistItems(ctx, pl.ID)
		is.NoErr(err)
		is.Equal(len(items), len(ids))
		for i, item := range items {
			is.Equal(item.VideoID, move.want[i])
			is.Equal(item.Position, int64(i))
		}
	}
}

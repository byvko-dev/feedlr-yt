package database

import (
	"testing"

	"github.com/cufee/feedlr-yt/internal/database/models"
	"github.com/matryer/is"
)

func TestPendingTVProgressAcrossReplicas(t *testing.T) {
	is, ctx := is.New(t), t.Context()
	clients := newTestClients(t, 2)
	a, b := clients[0], clients[1]
	for _, user := range []string{"viewer", "other", "hidden"} {
		_, err := a.CreateUser(ctx, user, user)
		is.NoErr(err)
		state, err := a.PatchViewState(ctx, user, "first", ViewStatePatch{Progress: new(70), DeferMissingTV: true})
		is.NoErr(err)
		is.True(state.Pending)
	}
	claims := concurrently(t, 2, func(i int) ([]TVProgressKey, error) {
		return clients[i].ClaimPendingTVProgress(ctx, 2)
	})
	keys := append(claims[0], claims[1]...)
	is.Equal(len(keys), 3)
	// A failed promotion must roll back the deletion. A newer observation
	// while the import is running must replace the earlier position.
	viewer := TVProgressKey{UserID: "viewer", VideoID: "first"}
	is.True(IsErrNotFound(b.ApplyPendingTVProgress(ctx, viewer)))
	_, err := a.PatchViewState(ctx, "other", "first", ViewStatePatch{Progress: new(295), DeferMissingTV: true})
	is.NoErr(err)
	more, err := a.ClaimPendingTVProgress(ctx, 3)
	is.NoErr(err)
	is.Equal(len(more), 0)
	is.NoErr(a.UpsertChannel(ctx, &models.Channel{ID: "ch", Title: "Sample"}))
	for _, id := range []string{"first", "second"} {
		is.NoErr(a.UpsertVideos(ctx, &models.Video{ID: id, ChannelID: "ch", Type: "video", Duration: 300}))
	}
	// Metadata arrived separately. A web player opening before promotion
	// must still see the position that survived the rolled back transaction.
	resume, err := a.GetUserViews(ctx, "viewer", "first")
	is.NoErr(err)
	is.Equal(len(resume), 1)
	is.Equal(resume[0].Progress, int64(70))
	_, err = a.SetWatchLaterMembership(ctx, "other", "first", true)
	is.NoErr(err)
	_, err = a.PatchViewState(ctx, "other", "second", ViewStatePatch{Progress: new(20)})
	is.NoErr(err)
	_, err = a.PatchViewState(ctx, "hidden", "first", ViewStatePatch{Hidden: new(true)})
	is.NoErr(err)
	_, err = a.PatchViewState(ctx, "viewer", "first", ViewStatePatch{Progress: new(9)})
	is.NoErr(err)
	for _, key := range keys {
		is.NoErr(b.ApplyPendingTVProgress(ctx, key))
	}
	for user, progress := range map[string]int64{"viewer": 9, "other": 295, "hidden": 70} {
		views, err := a.GetUserViews(ctx, user)
		is.NoErr(err)
		if user == "other" {
			is.Equal(len(views), 2)
			is.Equal(views[0].VideoID, "second")
			views = views[1:]
		}
		is.Equal(len(views), 1)
		is.Equal(views[0].Progress, progress)
		is.Equal(views[0].Hidden.Bool, user == "hidden")
	}
	pl, err := a.GetPlaylistBySlug(ctx, "other", "watch-later")
	is.NoErr(err)
	ids, err := a.GetPlaylistVideoIDs(ctx, pl.ID)
	is.NoErr(err)
	is.Equal(len(ids), 0)
}

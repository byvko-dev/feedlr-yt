package database

import (
	"testing"
	"time"

	"github.com/aarondl/null/v9"
	"github.com/cufee/feedlr-yt/internal/database/models"
	"github.com/matryer/is"
)

func TestPodcastFeedRefreshKeepsShowIdentityAndSubscriptions(t *testing.T) {
	is := is.New(t)
	c := newTestClient(t)
	ctx := t.Context()
	created := time.Unix(1000, 0)
	for _, id := range []string{"subscribed", "other"} {
		is.NoErr(c.UpsertChannel(ctx, &models.Channel{ID: id}))
		is.NoErr(c.UpsertPodcastShow(ctx, &models.PodcastShow{
			ChannelID: id, CreatedAt: created, FeedURL: "https://example.test/" + id, Etag: null.StringFrom("old"),
		}))
	}
	for _, id := range []string{"first", "second"} {
		_, err := c.CreateUser(ctx, id, id)
		is.NoErr(err)
		_, err = c.NewSubscription(ctx, id, "subscribed")
		is.NoErr(err)
	}
	show, err := c.GetPodcastShow(ctx, "subscribed")
	is.NoErr(err)
	is.Equal(show.Etag, null.StringFrom("old"))
	is.NoErr(c.SavePodcastFeedAlias(ctx, show.FeedURL, show.ChannelID))
	updated := &models.PodcastShow{ChannelID: show.ChannelID, FeedURL: "https://example.test/new", LastModified: null.StringFrom("today")}
	is.NoErr(c.UpsertPodcastShow(ctx, updated))
	stored, err := c.GetPodcastShowByFeedURL(ctx, updated.FeedURL)
	is.NoErr(err)
	is.True(stored.CreatedAt.Equal(created))
	is.True(!stored.Etag.Valid)
	is.Equal(stored.LastModified, updated.LastModified)
	alias, err := c.GetPodcastFeedAlias(ctx, "HTTPS://EXAMPLE.TEST/subscribed#section")
	is.NoErr(err)
	is.Equal(alias, stored.ChannelID)
	ids, err := c.SubscribedPodcastShowChannelIDs(ctx)
	is.NoErr(err)
	is.Equal(ids, []string{show.ChannelID})
}

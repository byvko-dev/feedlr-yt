package database

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/cufee/feedlr-yt/internal/database/models"
	"github.com/matryer/is"
)

func TestInsertAndGetChannels(t *testing.T) {
	is := is.New(t)

	c := newTestClient(t)

	c1 := models.Channel{
		ID:          "channel-1",
		Title:       "Channel 1 Title",
		Description: "Channel 1 Description",
	}
	err := c.UpsertChannel(context.Background(), &c1)
	is.NoErr(err)

	rc1, err := c.GetChannel(context.Background(), "channel-1")
	is.NoErr(err)
	is.True(rc1.ID == c1.ID)
	is.True(rc1.Title == c1.Title)
	is.True(rc1.Description == c1.Description)

	rc2, err := c.GetChannels(context.Background())
	is.NoErr(err)
	is.True(len(rc2) == 1)
	is.True(rc2[0].ID == c1.ID)
}

func TestSubscribedChannelsLoadRelationsAndRefreshBySource(t *testing.T) {
	is := is.New(t)
	c := newTestClient(t)
	ctx := t.Context()
	_, err := c.CreateUser(ctx, "viewer", "viewer")
	is.NoErr(err)
	for _, id := range []string{"due", "fresh", "podcast"} {
		is.NoErr(c.UpsertChannel(ctx, &models.Channel{ID: id}))
		sub, err := c.NewSubscription(ctx, "viewer", id)
		is.NoErr(err)
		is.Equal(sub.VideoFilter, "all")
	}
	is.NoErr(c.UpsertPodcastShow(ctx, &models.PodcastShow{ChannelID: "podcast", FeedURL: "https://example.test/feed"}))

	subs, err := c.UserSubscriptions(ctx, "viewer", Subscription{}.WithChannel(), Subscription{}.WithChannelPodcastShow(), Subscription{}.WithUser())
	is.NoErr(err)
	is.Equal(len(subs), 3)
	for _, sub := range subs {
		ch := sub.R.Channel
		is.Equal(ch.ID, sub.ChannelID)
		is.True(ch.R.Subscriptions[0] == sub)
		is.Equal(ch.R.PodcastShow != nil, ch.ID == "podcast")
		is.True(sub.R.User == subs[0].R.User)
		is.Equal(len(sub.R.User.R.Subscriptions), 3)
	}

	// Only the five newest uploads count. Including the older backfill would
	// make the hourly channel appear too infrequent to refresh yet.
	now := time.Now()
	for _, id := range []string{"due", "fresh"} {
		latest := now
		if id == "due" {
			latest = latest.Add(-time.Hour)
		}
		for i, age := range []int{0, 1, 2, 3, 4, 240} {
			is.NoErr(c.UpsertVideos(ctx, &models.Video{
				ID: fmt.Sprintf("%s-%d", id, i), ChannelID: id, Type: "video",
				PublishedAt: latest.Add(-time.Duration(age) * time.Hour),
			}))
		}
	}
	ids, err := c.GetChannelsForUpdate(ctx)
	is.NoErr(err)
	is.Equal(ids, []string{"due"})
}

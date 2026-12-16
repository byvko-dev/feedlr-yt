package database

import (
	"fmt"
	"testing"
	"time"

	"github.com/cufee/feedlr-yt/internal/database/models"
	"github.com/matryer/is"
)

func TestSubscribedChannelsLoadRelationsAndRefreshBySource(t *testing.T) {
	is := is.New(t)
	c := newTestClient(t)
	ctx := t.Context()
	_, err := c.CreateUser(ctx, "viewer", "viewer")
	is.NoErr(err)
	for _, id := range []string{"due", "fresh", "podcast"} {
		is.NoErr(c.UpsertChannel(ctx, &models.Channel{ID: id}))
		_, err := c.NewSubscription(ctx, "viewer", id)
		is.NoErr(err)
	}
	is.NoErr(c.UpsertPodcastShow(ctx, &models.PodcastShow{ID: "podcast", FeedURL: "https://example.test/feed"}))

	_, err = c.CreateUser(ctx, "other", "other")
	is.NoErr(err)
	_, err = c.NewSubscription(ctx, "other", "due")
	is.NoErr(err)
	is.NoErr(c.UpdateSubscriptionFilter(ctx, "other", "due", "streams"))
	other, err := c.FindSubscription(ctx, "other", "due")
	is.NoErr(err)
	is.Equal(other.VideoFilter, "streams")
	is.NoErr(c.DeleteSubscription(ctx, "other", "due"))
	_, err = c.FindSubscription(ctx, "other", "due")
	is.True(IsErrNotFound(err))
	subs, err := c.UserSubscriptions(ctx, "viewer", "channel.podcast_show")
	is.NoErr(err)
	is.Equal(len(subs), 3)
	for _, sub := range subs {
		is.Equal(sub.VideoFilter, "all")
		ch := sub.Channel
		is.Equal(ch.ID, sub.ChannelID)
		is.Equal(ch.PodcastShow != nil, ch.ID == "podcast")
		if ch.PodcastShow != nil {
			is.Equal(ch.PodcastShow.ID, ch.ID)
			is.Equal(ch.PodcastShow.FeedURL, "https://example.test/feed")
		}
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
	stamp := now.Truncate(time.Microsecond)
	is.NoErr(c.SetChannelFeedUpdatedAt(ctx, "due", stamp))
	ch, err := c.GetChannel(ctx, "due", "podcast_show")
	is.NoErr(err)
	is.True(ch.FeedUpdatedAt.Equal(stamp) && ch.PodcastShow == nil)
}

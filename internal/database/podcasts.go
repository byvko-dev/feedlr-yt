package database

import (
	"cmp"
	"context"
	"time"

	"github.com/cufee/feedlr-yt/internal/database/models"
	"go.laravel.com/db"
)

type PodcastShowsClient interface {
	GetPodcastShow(ctx context.Context, channelID string) (*models.PodcastShow, error)
	GetPodcastShowByFeedURL(ctx context.Context, feedURL string) (*models.PodcastShow, error)
	SubscribedPodcastShowChannelIDs(ctx context.Context) ([]string, error)
	UpsertPodcastShow(ctx context.Context, show *models.PodcastShow) error
}

func (c *postgresClient) GetPodcastShow(ctx context.Context, channelID string) (*models.PodcastShow, error) {
	return oneRecord(db.Table("podcast_shows").WhereEq("channel_id", channelID).First[models.PodcastShow](c.context(ctx)))
}

func (c *postgresClient) GetPodcastShowByFeedURL(ctx context.Context, feedURL string) (*models.PodcastShow, error) {
	return oneRecord(db.Table("podcast_shows").WhereEq("feed_url", feedURL).First[models.PodcastShow](c.context(ctx)))
}

// SubscribedPodcastShowChannelIDs returns channel IDs of podcast shows that
// have at least one subscription.
func (c *postgresClient) SubscribedPodcastShowChannelIDs(ctx context.Context) ([]string, error) {
	subscribed := db.Table("subscriptions").WhereColumn("subscriptions.channel_id", "=", "podcast_shows.channel_id")
	return db.Table("podcast_shows").WhereExists(subscribed).Pluck[string](c.context(ctx), "channel_id")
}

func (c *postgresClient) UpsertPodcastShow(ctx context.Context, show *models.PodcastShow) error {
	show.UpdatedAt = time.Now()
	show.CreatedAt = cmp.Or(show.CreatedAt, show.UpdatedAt)
	_, err := db.Table("podcast_shows").Upsert(c.context(ctx), []db.Values{{
		"channel_id": show.ChannelID, "created_at": show.CreatedAt, "updated_at": show.UpdatedAt,
		"feed_url": show.FeedURL, "etag": show.Etag, "last_modified": show.LastModified,
	}}, []string{"channel_id"}, []string{"updated_at", "feed_url", "etag", "last_modified"})
	return err
}

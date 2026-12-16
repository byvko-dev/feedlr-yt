package database

import (
	"cmp"
	"context"
	"time"

	"github.com/cufee/feedlr-yt/internal/database/models"
	"go.laravel.com/db"
	"go.laravel.com/model"
)

type PodcastShowsClient interface {
	PodcastFeedAliasesClient
	GetPodcastShow(ctx context.Context, channelID string) (*models.PodcastShow, error)
	GetPodcastShowByFeedURL(ctx context.Context, feedURL string) (*models.PodcastShow, error)
	SubscribedPodcastShowChannelIDs(ctx context.Context) ([]string, error)
	UpsertPodcastShow(ctx context.Context, show *models.PodcastShow) error
}

func (c *postgresClient) GetPodcastShow(ctx context.Context, channelID string) (*models.PodcastShow, error) {
	return oneRecord(model.Find[models.PodcastShow](c.context(ctx), channelID))
}

func (c *postgresClient) GetPodcastShowByFeedURL(ctx context.Context, feedURL string) (*models.PodcastShow, error) {
	return oneRecord(model.Query[models.PodcastShow]().WhereEq("feed_url", feedURL).First(c.context(ctx)))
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
	_, err := model.Upsert(c.context(ctx), []models.PodcastShow{*show}, []string{"channel_id"})
	return err
}

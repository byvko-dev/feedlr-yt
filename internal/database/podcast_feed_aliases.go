package database

import (
	"context"
	"net/url"
	"strings"

	"go.laravel.com/db"
)

// Catalog URLs can redirect to a canonical RSS feed. Keep the observed mapping
// so discovery does not invent another show ID or forget subscription state.
type PodcastFeedAliasesClient interface {
	GetPodcastFeedAlias(context.Context, string) (string, error)
	SavePodcastFeedAlias(context.Context, string, string) error
}

func feedAliasURL(raw string) string {
	value := strings.TrimSpace(raw)
	parsed, err := url.Parse(value)
	if err != nil {
		return value
	}
	parsed.Scheme = strings.ToLower(parsed.Scheme)
	parsed.Host = strings.ToLower(parsed.Host)
	parsed.Fragment = ""
	return parsed.String()
}

func (c *postgresClient) GetPodcastFeedAlias(ctx context.Context, feedURL string) (string, error) {
	return db.Table("podcast_feed_aliases").WhereEq("feed_url", feedAliasURL(feedURL)).Value[string](c.context(ctx), "channel_id")
}

func (c *postgresClient) SavePodcastFeedAlias(ctx context.Context, feedURL, channelID string) error {
	_, err := db.Table("podcast_feed_aliases").Upsert(c.context(ctx), []db.Values{{
		"feed_url": feedAliasURL(feedURL), "channel_id": channelID,
	}}, []string{"feed_url"}, nil)
	return err
}

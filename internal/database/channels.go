package database

import (
	"cmp"
	"context"
	"errors"
	"time"

	"github.com/cufee/feedlr-yt/internal/database/models"
	"go.laravel.com/db"
	"go.laravel.com/model"
)

type ChannelsClient interface {
	GetChannel(ctx context.Context, id string, with ...string) (*models.Channel, error)
	GetChannelsForUpdate(ctx context.Context) ([]string, error)
	UpsertChannel(ctx context.Context, data *models.Channel) error
	SetChannelFeedUpdatedAt(ctx context.Context, channelID string, updatedAt time.Time) error
}

func (c *postgresClient) GetChannel(ctx context.Context, id string, with ...string) (*models.Channel, error) {
	return oneRecord(model.Query[models.Channel]().With(with...).Find(c.context(ctx), id))
}

func (c *postgresClient) GetChannelsForUpdate(ctx context.Context) ([]string, error) {
	ctx = c.context(ctx)
	// The RSS poller handles podcast channels separately.
	channelIDs, err := db.Table("subscriptions").Distinct().
		WhereNotIn("channel_id", db.Table("podcast_shows").Select("channel_id")).
		Pluck[string](ctx, "channel_id")
	if err != nil || len(channelIDs) == 0 {
		return nil, err
	}

	videos, err := db.Table("videos").Select("channel_id", "published_at").
		WhereIn("channel_id", channelIDs).OrderByDesc("published_at").
		Limit(5).LimitPer("channel_id").Get[models.Video](ctx)
	if err != nil {
		return nil, err
	}
	uploads := make(map[string][]time.Time)
	for _, v := range videos {
		uploads[v.ChannelID] = append(uploads[v.ChannelID], v.PublishedAt)
	}

	var due []string
	for _, id := range channelIDs {
		times := uploads[id]
		// Wait half the mean interval between the last five uploads.
		if n := len(times); n >= 3 && time.Since(times[0]) < times[0].Sub(times[n-1])/time.Duration(2*(n-1)) {
			continue
		}
		due = append(due, id)
	}
	return due, nil
}

func (c *postgresClient) UpsertChannel(ctx context.Context, data *models.Channel) error {
	if data == nil {
		return errors.New("no channel provided for upsert")
	}
	data.ID = ensureID(data.ID)
	data.UpdatedAt = time.Now().UTC()
	data.CreatedAt = cmp.Or(data.CreatedAt, data.UpdatedAt)
	_, err := model.Upsert(c.context(ctx), []models.Channel{*data}, []string{"id"})
	return err
}

func (c *postgresClient) SetChannelFeedUpdatedAt(ctx context.Context, channelID string, updatedAt time.Time) error {
	_, err := db.Table("channels").WhereEq("id", channelID).Update(c.context(ctx), db.Values{"feed_updated_at": updatedAt})
	return err
}

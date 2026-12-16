package database

import (
	"context"
	"database/sql"

	"github.com/cufee/feedlr-yt/internal/database/models"
	"go.laravel.com/db"
	"go.laravel.com/model"
)

type SubscriptionsClient interface {
	NewSubscription(ctx context.Context, userID, channelID string) (*models.Subscription, error)
	FindSubscription(ctx context.Context, userID, channelID string) (*models.Subscription, error)
	UserSubscriptions(ctx context.Context, userID string, with ...string) ([]models.Subscription, error)
	UpdateSubscriptionFilter(ctx context.Context, userID, channelID, filter string) error
	DeleteSubscription(ctx context.Context, userID, channelID string) error
}

func (c *postgresClient) NewSubscription(ctx context.Context, userID, channelID string) (*models.Subscription, error) {
	sub := models.Subscription{ID: ensureID(""), UserID: userID, ChannelID: channelID}
	if err := model.Create(c.context(ctx), &sub); err != nil {
		return nil, err
	}
	return &sub, nil
}

func (c *postgresClient) UserSubscriptions(ctx context.Context, userID string, with ...string) ([]models.Subscription, error) {
	return model.Query[models.Subscription]().WhereEq("user_id", userID).With(with...).Get(c.context(ctx))
}

func subscription(userID, channelID string) *model.Builder[models.Subscription] {
	return model.Query[models.Subscription]().WhereEq("user_id", userID).WhereEq("channel_id", channelID)
}

func (c *postgresClient) FindSubscription(ctx context.Context, userID, channelID string) (*models.Subscription, error) {
	return oneRecord(subscription(userID, channelID).First(c.context(ctx)))
}

func (c *postgresClient) DeleteSubscription(ctx context.Context, userID, channelID string) error {
	_, err := subscription(userID, channelID).Delete(c.context(ctx))
	return err
}

func (c *postgresClient) UpdateSubscriptionFilter(ctx context.Context, userID, channelID, filter string) error {
	n, err := subscription(userID, channelID).Update(c.context(ctx), db.Values{"video_filter": filter})
	if err == nil && n == 0 {
		return sql.ErrNoRows
	}
	return err
}

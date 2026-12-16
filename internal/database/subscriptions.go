package database

import (
	"context"
	"time"

	"github.com/cufee/feedlr-yt/internal/database/models"
	"github.com/pkg/errors"
	"go.laravel.com/db"
)

type SubscriptionsClient interface {
	NewSubscription(ctx context.Context, userID string, channelID string) (*models.Subscription, error)
	FindSubscription(ctx context.Context, userID string, channelID string, opts ...SubscriptionQuery) (*models.Subscription, error)
	UserSubscriptions(ctx context.Context, userID string, o ...SubscriptionQuery) ([]*models.Subscription, error)
	GetSubscription(ctx context.Context, id string, opts ...SubscriptionQuery) (*models.Subscription, error)
	UpdateSubscription(ctx context.Context, sub *models.Subscription) error
	DeleteSubscription(ctx context.Context, userID string, channelID string) error
}

type subscriptionQuery struct {
	withChannel     bool
	withUser        bool
	withPodcastShow bool
}

type SubscriptionQuery func(*subscriptionQuery)

type subscriptionGetOptionSlice []SubscriptionQuery

func (s subscriptionGetOptionSlice) opts() subscriptionQuery {
	var o subscriptionQuery
	for _, apply := range s {
		apply(&o)
	}
	return o
}

type Subscription struct{}

func (Subscription) WithChannel() SubscriptionQuery {
	return func(o *subscriptionQuery) {
		o.withChannel = true
	}
}
func (Subscription) WithUser() SubscriptionQuery {
	return func(o *subscriptionQuery) {
		o.withUser = true
	}
}
func (Subscription) WithChannelPodcastShow() SubscriptionQuery {
	return func(o *subscriptionQuery) {
		o.withPodcastShow = true
	}
}

func (c *postgresClient) NewSubscription(ctx context.Context, userID, channelID string) (*models.Subscription, error) {
	now := time.Now().UTC()
	return oneRecord(db.Table("subscriptions").InsertReturning[models.Subscription](c.context(ctx), db.Values{
		"id": ensureID(""), "created_at": now, "updated_at": now,
		"user_id": userID, "channel_id": channelID, "favorite": false,
	}))
}

func (c *postgresClient) UserSubscriptions(ctx context.Context, userID string, o ...SubscriptionQuery) ([]*models.Subscription, error) {
	query := db.Table("subscriptions").WhereEq("user_id", userID)
	subs, err := getPointers[models.Subscription](c.context(ctx), query)
	if err != nil {
		return nil, err
	}
	if err := c.loadSubscriptionRelations(ctx, subs, subscriptionGetOptionSlice(o).opts()); err != nil {
		return nil, err
	}
	return subs, nil
}

func (c *postgresClient) FindSubscription(ctx context.Context, userID, channelID string, o ...SubscriptionQuery) (*models.Subscription, error) {
	query := db.Table("subscriptions").WhereEq("user_id", userID).WhereEq("channel_id", channelID)
	return c.firstSubscription(ctx, query, o)
}

func (c *postgresClient) GetSubscription(ctx context.Context, id string, o ...SubscriptionQuery) (*models.Subscription, error) {
	return c.firstSubscription(ctx, db.Table("subscriptions").WhereEq("id", id), o)
}

func (c *postgresClient) firstSubscription(ctx context.Context, query *db.Query, o subscriptionGetOptionSlice) (*models.Subscription, error) {
	sub, err := oneRecord(query.First[models.Subscription](c.context(ctx)))
	if err != nil {
		return nil, err
	}
	opts := o.opts()
	opts.withPodcastShow = false // Only UserSubscriptions loads nested podcast shows.
	if err := c.loadSubscriptionRelations(ctx, []*models.Subscription{sub}, opts); err != nil {
		return nil, err
	}
	return sub, nil
}

// Each lookup is either a single subscription or all subscriptions for one user.
func (c *postgresClient) loadSubscriptionRelations(ctx context.Context, subs []*models.Subscription, opts subscriptionQuery) error {
	if len(subs) == 0 || !(opts.withChannel || opts.withUser) {
		return nil
	}
	for _, sub := range subs {
		sub.R = &models.SubscriptionRelations{}
	}
	if opts.withChannel {
		channels := make(map[string]*models.Channel, len(subs))
		for _, sub := range subs {
			channels[sub.ChannelID] = nil
		}
		if err := c.loadRelatedChannels(ctx, channels, opts.withPodcastShow); err != nil {
			return errors.Wrap(err, "failed to load subscription channel")
		}
		for _, sub := range subs {
			if ch := channels[sub.ChannelID]; ch != nil {
				sub.R.Channel = ch
				ch.R.Subscriptions = append(ch.R.Subscriptions, sub)
			}
		}
	}
	if opts.withUser {
		user, err := c.GetUser(ctx, subs[0].UserID)
		if err != nil {
			return errors.Wrap(err, "failed to load subscription user")
		}
		user.R = &models.UserRelations{Subscriptions: subs}
		for _, sub := range subs {
			sub.R.User = user
		}
	}
	return nil
}

func (c *postgresClient) DeleteSubscription(ctx context.Context, userID string, channelID string) error {
	_, err := db.Table("subscriptions").WhereEq("user_id", userID).WhereEq("channel_id", channelID).Delete(c.context(ctx))
	return err
}

func (c *postgresClient) UpdateSubscription(ctx context.Context, sub *models.Subscription) error {
	sub.UpdatedAt = time.Now().UTC()
	_, err := db.Table("subscriptions").WhereEq("id", sub.ID).Update(c.context(ctx), db.Values{
		"updated_at": sub.UpdatedAt, "favorite": sub.Favorite, "video_filter": sub.VideoFilter,
		"channel_id": sub.ChannelID, "user_id": sub.UserID,
	})
	return err
}

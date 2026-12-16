package logic

import (
	"context"
	"fmt"
	"time"

	"github.com/cufee/feedlr-yt/internal/database"
	"github.com/cufee/feedlr-yt/internal/types"
)

func (l *Library) GetUserSubscribedChannels(ctx context.Context, userID string) ([]types.ChannelProps, error) {
	subscriptions, err := l.DB.UserSubscriptions(ctx, userID,
		database.Subscription{}.WithChannel(), database.Subscription{}.WithChannelPodcastShow())
	if err != nil {
		return nil, fmt.Errorf("get subscriptions: %w", err)
	}
	var channels []types.ChannelProps
	for _, sub := range subscriptions {
		if sub.R != nil && sub.R.Channel != nil {
			channels = append(channels, types.SubscriptionChannelModelToProps(sub))
		}
	}
	return channels, nil
}

func (l *Library) SubscriptionExists(ctx context.Context, userID, channelID string) (bool, error) {
	_, err := l.DB.FindSubscription(ctx, userID, channelID)
	if database.IsErrNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("find subscription: %w", err)
	}
	return true, nil
}

func (l *Library) NewSubscription(ctx context.Context, userID, channelID string) (*types.ChannelProps, error) {
	channel, _, err := l.getChannel(ctx, channelID)
	if err != nil {
		return nil, err
	}
	if _, err := l.DB.NewSubscription(ctx, userID, channel.ID); err != nil {
		return nil, fmt.Errorf("create subscription: %w", err)
	}
	props := types.ChannelModelToProps(channel)
	if !props.IsPodcast && time.Since(channel.FeedUpdatedAt) >= time.Hour {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			_, _ = l.CacheChannelVideos(ctx, 3, channelID)
		}()
	}
	return &props, nil
}

func (l *Library) DeleteSubscription(ctx context.Context, userID, channelID string) error {
	return l.DB.DeleteSubscription(ctx, userID, channelID)
}

func (l *Library) UpdateSubscriptionFilter(ctx context.Context, userID, channelID string, filter types.VideoFilter) error {
	sub, err := l.DB.FindSubscription(ctx, userID, channelID)
	if err != nil {
		return fmt.Errorf("find subscription: %w", err)
	}
	sub.VideoFilter = string(filter)
	if err := l.DB.UpdateSubscription(ctx, sub); err != nil {
		return fmt.Errorf("update subscription: %w", err)
	}
	return nil
}

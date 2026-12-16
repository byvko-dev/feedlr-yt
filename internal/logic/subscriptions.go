package logic

import (
	"context"
	"fmt"
	"time"

	"github.com/cufee/feedlr-yt/internal/database"
	"github.com/cufee/feedlr-yt/internal/types"
	"go.laravel.com"
)

func (l *Library) GetUserSubscribedChannels(ctx context.Context, userID string) ([]types.ChannelProps, error) {
	subscriptions, err := l.DB.UserSubscriptions(ctx, userID, "channel.podcast_show")
	if err != nil {
		return nil, fmt.Errorf("get subscriptions: %w", err)
	}
	var channels []types.ChannelProps
	for _, sub := range subscriptions {
		if sub.Channel != nil {
			channel := types.ChannelModelToProps(sub.Channel)
			channel.VideoFilter = types.VideoFilter(sub.VideoFilter)
			channels = append(channels, channel)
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

func (l *Library) NewSubscription(ctx context.Context, userID, channelID string) error {
	channel, _, err := l.getChannel(ctx, channelID)
	if err != nil {
		return err
	}
	if _, err := l.DB.NewSubscription(ctx, userID, channel.ID); err != nil {
		return fmt.Errorf("create subscription: %w", err)
	}
	if channel.PodcastShow == nil && time.Since(channel.FeedUpdatedAt) >= time.Hour {
		laravel.Background(ctx, func(ctx context.Context) error {
			ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
			defer cancel()
			_, err := l.CacheChannelVideos(ctx, 3, channelID)
			return err
		})
	}
	return nil
}

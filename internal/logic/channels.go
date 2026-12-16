package logic

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/cufee/feedlr-yt/internal/api/youtube"
	"github.com/cufee/feedlr-yt/internal/database"
	"github.com/cufee/feedlr-yt/internal/database/models"
	"github.com/cufee/feedlr-yt/internal/types"
)

var ErrRefreshTooSoon = errors.New("channel feed was refreshed recently")

// Podcast shows are local channels maintained by the RSS poller, not YouTube.
func (l *Library) getChannel(ctx context.Context, channelID string) (channel *models.Channel, cached bool, err error) {
	show, err := l.DB.GetPodcastShow(ctx, channelID)
	if err != nil && !database.IsErrNotFound(err) {
		return nil, false, fmt.Errorf("check podcast show: %w", err)
	}
	if show == nil {
		return l.CacheChannel(ctx, channelID)
	}
	channel, err = l.DB.GetChannel(ctx, channelID)
	if err != nil {
		return nil, false, err
	}
	channel.R = &models.ChannelRelations{PodcastShow: show}
	return channel, true, nil
}

func (l *Library) GetChannelPageProps(ctx context.Context, userID, channelID string) (*types.ChannelPageProps, error) {
	var channel *models.Channel
	var err error
	cached := true
	if l.YouTube == nil {
		channel, err = l.DB.GetChannel(ctx, channelID, database.Channel.WithPodcastShow())
	} else {
		channel, cached, err = l.getChannel(ctx, channelID)
	}
	if err != nil {
		return nil, err
	}
	channelProps := types.ChannelModelToProps(channel)
	if channelProps.IsPodcast && channel.FeedUpdatedAt.Before(time.Unix(1, 0)) {
		updatedAt := channel.UpdatedAt
		if updatedAt.IsZero() {
			updatedAt = time.Now()
		}
		if err := l.DB.SetChannelFeedUpdatedAt(ctx, channelID, updatedAt); err != nil {
			return nil, fmt.Errorf("repair podcast feed refresh time: %w", err)
		}
		channelProps.FeedUpdatedAt = updatedAt
	}
	props := &types.ChannelPageProps{
		Authenticated: userID != "",
		VideoFilter:   types.VideoFilterAll,
		Channel:       types.ChannelWithVideosProps{ChannelProps: channelProps},
	}
	if props.Authenticated {
		sub, err := l.DB.FindSubscription(ctx, userID, channelID)
		if err == nil {
			props.Subscribed = true
			if sub.VideoFilter != "" {
				props.VideoFilter = types.VideoFilter(sub.VideoFilter)
			}
		} else if !database.IsErrNotFound(err) {
			return nil, fmt.Errorf("find subscription: %w", err)
		}
	}

	videos, err := l.GetChannelVideosFiltered(ctx, 24, props.VideoFilter, channelID)
	if err != nil && !database.IsErrNotFound(err) && !errors.Is(err, youtube.ErrLoginRequired) {
		return nil, err
	}
	if len(videos) == 0 && !cached {
		inserted, err := l.CacheChannelVideos(ctx, 3, channelID)
		if err != nil && !errors.Is(err, youtube.ErrLoginRequired) {
			return nil, fmt.Errorf("cache channel videos: %w", err)
		}
		slices.SortFunc(inserted, func(a, b *models.Video) int { return b.PublishedAt.Compare(a.PublishedAt) })
		for _, v := range inserted {
			if matchesFilter(youtube.VideoType(v.Type), props.VideoFilter) {
				videos = append(videos, types.VideoModelToProps(v, channelProps))
			}
		}
	}
	if len(videos) == 0 && channelProps.IsPodcast {
		if err := l.CachePodcastEpisodes(ctx, 24, channelID); err == nil {
			videos, err = l.GetChannelVideosFiltered(ctx, 24, types.VideoFilterAll, channelID)
			if err != nil && !database.IsErrNotFound(err) {
				return nil, err
			}
		}
	}

	// Show at most four complete rows, retaining a short first row.
	if len(videos) > 3 {
		videos = videos[:min(12, len(videos)/3*3)]
	}
	if props.Authenticated {
		if err := l.applyUserViews(ctx, userID, videos); err != nil {
			return nil, err
		}
	}
	props.Channel.Videos = videos
	return props, nil
}

func (l *Library) RefreshChannelFeed(ctx context.Context, channelID string) (time.Time, error) {
	channel, _, err := l.getChannel(ctx, channelID)
	if err != nil {
		return time.Time{}, err
	}
	if time.Since(channel.FeedUpdatedAt) < time.Hour {
		return channel.FeedUpdatedAt, ErrRefreshTooSoon
	}

	if channel.R.GetPodcastShow() != nil {
		err = l.CachePodcastEpisodes(ctx, 25, channelID)
	} else {
		_, err = l.CacheChannelVideos(ctx, 12, channelID)
	}
	if err != nil {
		return channel.FeedUpdatedAt, err
	}
	updatedAt := time.Now()
	if err := l.DB.SetChannelFeedUpdatedAt(ctx, channelID, updatedAt); err != nil {
		return updatedAt, fmt.Errorf("update channel refresh time: %w", err)
	}
	return updatedAt, nil
}

func (l *Library) SearchChannels(ctx context.Context, userID, query string, limit int) ([]types.ChannelSearchResultProps, error) {
	if l.YouTube == nil {
		return nil, errors.New("youtube client is unavailable")
	}
	var wg sync.WaitGroup
	var channels []youtube.Channel
	var searchErr error
	wg.Go(func() { channels, searchErr = l.YouTube.SearchChannelsContext(ctx, query, limit) })
	subscriptions, err := l.DB.UserSubscriptions(ctx, userID)
	wg.Wait()
	if searchErr != nil {
		return nil, fmt.Errorf("search channels: %w", searchErr)
	}
	if err != nil {
		return nil, fmt.Errorf("get user subscriptions: %w", err)
	}
	subscribed := make(map[string]bool, len(subscriptions))
	for _, sub := range subscriptions {
		subscribed[sub.ChannelID] = true
	}
	var props []types.ChannelSearchResultProps
	for _, channel := range channels {
		props = append(props, types.ChannelSearchResultProps{Channel: channel, Subscribed: subscribed[channel.ID]})
	}
	return props, nil
}

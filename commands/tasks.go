package commands

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"time"

	"golang.org/x/sync/errgroup"
)

func (t *Tasks) cleanupExpiredPlaylistItems(ctx context.Context) error {
	deleted, err := t.Library.DB.CleanupExpiredPlaylistItems(ctx)
	if err == nil && deleted > 0 {
		slog.InfoContext(ctx, "deleted expired playlist items", "count", deleted)
	}
	return err
}

func (t *Tasks) cacheAllPodcastEpisodes(ctx context.Context) error {
	queryCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	channels, err := t.Library.DB.SubscribedPodcastShowChannelIDs(queryCtx)
	cancel()
	t.Library.Metrics.ObserveVideoRefresh("cache_all_podcasts_fetch_shows", err)
	if err != nil {
		return err
	}
	return t.refreshChannels(ctx, "cache_all_podcasts", channels, time.Minute, func(ctx context.Context, id string) error {
		err := t.Library.CachePodcastEpisodes(ctx, 25, id)
		t.Library.Metrics.ObserveVideoRefresh("cache_podcast_show", err)
		return err
	})
}

func (t *Tasks) cacheAllChannelsWithVideos(ctx context.Context) error {
	queryCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	channels, err := t.Library.DB.GetChannelsForUpdate(queryCtx)
	cancel()
	t.Library.Metrics.ObserveVideoRefresh("cache_all_channels_fetch_channels", err)
	if err != nil {
		return err
	}
	return t.refreshChannels(ctx, "cache_all_channels", channels, 5*time.Minute, func(ctx context.Context, id string) error {
		// CacheChannelVideos records the per-channel refresh metric.
		_, err := t.Library.CacheChannelVideos(ctx, 12, id)
		return err
	})
}

// A bad feed should not prevent refreshing the others. Only cancellation of
// the whole task stops dispatch, including workers waiting for a free slot.
func (t *Tasks) refreshChannels(ctx context.Context, metric string, ids []string, timeout time.Duration, refresh func(context.Context, string) error) error {
	var group errgroup.Group
	group.SetLimit(10)
	for _, id := range ids {
		if ctx.Err() != nil {
			break
		}
		group.Go(func() error {
			if err := ctx.Err(); err != nil {
				return err
			}
			ctx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			if err := refresh(ctx, id); err != nil {
				return fmt.Errorf("refresh channel %s: %w", id, err)
			}
			return ctx.Err()
		})
	}
	err := cmp.Or(group.Wait(), ctx.Err())
	t.Library.Metrics.ObserveVideoRefresh(metric, err)
	if err == nil {
		t.Library.Metrics.AddVideoRefreshItems(metric, len(ids))
	}
	return err
}

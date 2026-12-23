package logic

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/cufee/feedlr-yt/internal/api/youtube"
	"github.com/cufee/feedlr-yt/internal/database"
	"github.com/cufee/feedlr-yt/internal/database/models"
	"github.com/cufee/feedlr-yt/internal/metrics"
	"github.com/cufee/feedlr-yt/internal/types"
	"github.com/rs/zerolog/log"
)

func (l *Library) CacheChannelVideos(ctx context.Context, limit int, channelIDs ...string) (updates []*models.Video, err error) {
	defer func() { l.Metrics.ObserveVideoRefresh("cache_channel_videos", err) }()
	if len(channelIDs) == 0 {
		return nil, errors.New("at least 1 channel id is required")
	}

	for _, channelID := range channelIDs {
		channelCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		channel, _, err := l.CacheChannel(channelCtx, channelID)
		cancel()
		if err != nil {
			return updates, err
		}

		// A members-first upload can open to everyone weeks after publication.
		queryCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		skip, err := l.DB.GetCachedVideoIDs(queryCtx, channelID, 50)
		var retry []string
		if err == nil {
			retry, err = l.DB.GetRestrictedVideoIDs(queryCtx, channelID, 50)
		}
		cancel()
		if err != nil {
			return updates, fmt.Errorf("find cached videos: %w", err)
		}
		var since time.Time
		if !channel.FeedUpdatedAt.IsZero() {
			lookback := max(72*time.Hour, 2*(time.Since(channel.FeedUpdatedAt)+time.Hour))
			since = time.Now().Add(-lookback)
		}
		videos, hidden, fetchErr := l.YouTube.GetChannelUploads(ctx, channel.UploadsPlaylistID, since, limit, skip, retry)
		var rows []*models.Video
		for _, video := range append(videos, hidden...) {
			rows = append(rows, &models.Video{
				ChannelID:   channelID,
				ID:          video.ID,
				Type:        string(video.Type),
				Title:       resolveVideoTitle(video.Title, "", video.ID, video.Type),
				Duration:    int64(video.Duration),
				Description: video.Description,
				PublishedAt: video.PublishedAt,
			})
		}
		added := 0
		if len(rows) > 0 {
			writeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			err = l.DB.UpsertVideos(writeCtx, rows...)
			cancel()
			if err != nil {
				return updates, fmt.Errorf("cache channel videos: %w", err)
			}
			for _, row := range rows {
				if matchesFilter(youtube.VideoType(row.Type), types.VideoFilterAll) {
					updates = append(updates, row)
					added++
				}
			}
			l.Metrics.AddVideoRefreshItems("cache_channel_videos", added)
		}
		// Keep the old cutoff after a partial failure so we retry older uploads.
		if fetchErr != nil && added == 0 {
			return updates, fmt.Errorf("get playlist videos: %w", fetchErr)
		}
		if fetchErr != nil || added == 0 {
			continue
		}
		updateCtx, cancel := context.WithTimeout(ctx, time.Second)
		err = l.DB.SetChannelFeedUpdatedAt(updateCtx, channelID, time.Now())
		cancel()
		if err != nil {
			return updates, err
		}
	}
	return updates, nil
}

// CacheChannel reports whether the channel already existed, even if refreshed.
func (l *Library) CacheChannel(ctx context.Context, channelID string) (*models.Channel, bool, error) {
	if l.YouTube == nil {
		err := errors.New("youtube client is unavailable")
		l.Metrics.ObserveVideoRefresh("cache_channel", err)
		return nil, false, err
	}
	return cacheChannel(ctx, l.DB, channelID, l.YouTube.GetChannelPage, l.Metrics)
}

func cacheChannel(
	ctx context.Context,
	db database.ChannelsClient,
	channelID string,
	fetch func(context.Context, string) (*youtube.Channel, error),
	recorders ...*metrics.Recorder,
) (record *models.Channel, cached bool, err error) {
	metric := "cache_channel"
	for _, recorder := range recorders {
		defer func() { recorder.ObserveVideoRefresh(metric, err) }()
	}
	uploadsID, err := youtube.ChannelUploadsPlaylistID(channelID)
	if err != nil {
		return nil, false, err
	}

	queryCtx, cancel := context.WithTimeout(ctx, time.Second)
	record, err = db.GetChannel(queryCtx, channelID)
	cancel()
	if database.IsErrNotFound(err) {
		record = nil
	} else if err != nil {
		return nil, false, fmt.Errorf("get channel: %w", err)
	}
	cached = record != nil
	if cached && time.Since(record.UpdatedAt) < 7*24*time.Hour {
		if record.UploadsPlaylistID == uploadsID {
			return record, true, nil
		}
	} else {
		channel, err := fetch(ctx, channelID)
		if err == nil && (channel == nil || channel.ID != channelID || channel.Title == "") {
			err = errors.New("public channel metadata is incomplete")
		}
		if err != nil {
			if !cached || ctx.Err() != nil {
				return nil, false, fmt.Errorf("get channel page: %w", err)
			}
			log.Warn().Err(err).Str("channelID", channelID).Msg("using stale channel after public metadata fetch failed")
			metric = "cache_channel_stale_fallback"
			record.UploadsPlaylistID = uploadsID
			return record, true, nil
		}
		if !cached {
			record = &models.Channel{ID: channelID}
		}
		record.Title = channel.Title
		if channel.Description != "" {
			record.Description = channel.Description
		}
		if channel.Thumbnail != "" {
			record.Thumbnail = channel.Thumbnail
		}
	}

	record.UploadsPlaylistID = uploadsID
	updateCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if err := db.UpsertChannel(updateCtx, record); err != nil {
		return nil, false, fmt.Errorf("cache channel: %w", err)
	}
	return record, cached, nil
}

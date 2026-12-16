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
	"github.com/rs/zerolog/log"
)

func (l *Library) CacheChannelVideos(ctx context.Context, limit int, channelIDs ...string) (updates []*models.Video, err error) {
	defer func() { l.Metrics.ObserveVideoRefresh("cache_channel_videos", err) }()
	if len(channelIDs) == 0 {
		return nil, errors.New("at least 1 channel id is required")
	}

	var refreshed []string
	for _, channelID := range channelIDs {
		channelCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		channel, _, err := l.CacheChannel(channelCtx, channelID)
		cancel()
		if err != nil {
			return nil, err
		}

		// Exclude successful imports, but retry failed videos from an overlapping window.
		queryCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		existing, err := l.DB.FindVideos(queryCtx, database.Video.Limit(24), database.Video.Channel(channelID),
			database.Video.TypeNot(string(youtube.VideoTypeFailed)), database.Video.Select("id", "channel_id", "type"))
		cancel()
		if err != nil && !database.IsErrNotFound(err) {
			return nil, fmt.Errorf("find cached videos: %w", err)
		}
		skip := make([]string, len(existing))
		for i, video := range existing {
			skip[i] = video.ID
		}
		// A new channel has no cutoff; doubling the age of a zero time overflows.
		var since time.Time
		if !channel.FeedUpdatedAt.IsZero() {
			since = time.Now().Add(-2 * (time.Since(channel.FeedUpdatedAt) + time.Hour))
		}
		videos, err := l.YouTube.GetPlaylistVideosContext(ctx, channel.UploadsPlaylistID, since, limit, skip...)
		if err != nil {
			return nil, fmt.Errorf("get playlist videos: %w", err)
		}
		for _, video := range videos {
			updates = append(updates, &models.Video{
				ChannelID:   channelID,
				ID:          video.ID,
				Type:        string(video.Type),
				Title:       resolveVideoTitle(video.Title, "", video.ID, video.Type),
				Duration:    int64(video.Duration),
				Description: video.Description,
				PublishedAt: video.PublishedAt,
				Private:     video.Type == youtube.VideoTypePrivate,
			})
		}
		if len(videos) > 0 {
			refreshed = append(refreshed, channelID)
		}
	}
	if len(updates) == 0 {
		return nil, nil
	}

	writeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	err = l.DB.UpsertVideos(writeCtx, updates...)
	cancel()
	if err != nil {
		return nil, fmt.Errorf("cache channel videos: %w", err)
	}
	l.Metrics.AddVideoRefreshItems("cache_channel_videos", len(updates))
	for _, channelID := range refreshed {
		updateCtx, cancel := context.WithTimeout(ctx, time.Second)
		err = l.DB.SetChannelFeedUpdatedAt(updateCtx, channelID, time.Now())
		cancel()
		if err != nil {
			return nil, err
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

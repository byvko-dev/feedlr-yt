package logic

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/cufee/feedlr-yt/internal/api/youtube"
	"github.com/cufee/feedlr-yt/internal/database"
	"github.com/cufee/feedlr-yt/internal/database/models"
	"github.com/rs/zerolog/log"
	"golang.org/x/sync/singleflight"
)

type tvMetadataStore interface {
	database.VideosClient
	database.ChannelsClient
	database.TVProgressClient
}

// TV imports deliberately bypass GetVideoByID and CacheChannel: those helpers
// can call Data API v3. Jobs also keep network requests off the lounge event loop.
type tvMetadataImporter struct {
	db           tvMetadataStore
	fetchVideo   func(context.Context, string) (*youtube.VideoDetails, error)
	fetchChannel func(context.Context, string) (*youtube.Channel, error)

	mu         sync.Mutex
	ctx        context.Context
	cancel     context.CancelFunc
	tasks      sync.WaitGroup
	claiming   bool
	active     int
	retryAfter map[string]time.Time
	videos     singleflight.Group
	channels   singleflight.Group
}

func newTVMetadataImporter(db tvMetadataStore, yt *youtube.Client) *tvMetadataImporter {
	ctx, cancel := context.WithCancel(context.Background())
	return &tvMetadataImporter{
		db: db, ctx: ctx, cancel: cancel,
		fetchVideo:   yt.GetVideoPlayerDetailsContext,
		fetchChannel: yt.GetChannelPage,
		retryAfter:   make(map[string]time.Time),
	}
}

func (m *tvMetadataImporter) shutdown() {
	m.mu.Lock()
	m.cancel()
	m.mu.Unlock()
	m.tasks.Wait()
}

// Claim only as much work as can start now. The periodic connection tick also
// drains observations left behind by failed imports and previous replicas.
func (m *tvMetadataImporter) dispatch() {
	m.mu.Lock()
	defer m.mu.Unlock()
	available := 3 - m.active
	if m.ctx.Err() != nil || m.claiming || available == 0 {
		return
	}
	m.claiming = true
	m.tasks.Go(func() {
		ctx, cancel := context.WithTimeout(m.ctx, 10*time.Second)
		defer cancel()
		keys, err := m.db.ClaimPendingTVProgress(ctx, available)
		m.mu.Lock()
		defer m.mu.Unlock()
		m.claiming = false
		if err != nil {
			log.Warn().Err(err).Msg("failed to claim pending TV progress")
			return
		}
		for _, key := range keys {
			m.active++
			m.tasks.Go(func() { m.run(key) })
		}
	})
}

func (m *tvMetadataImporter) run(key database.TVProgressKey) {
	defer func() {
		m.mu.Lock()
		m.active--
		m.mu.Unlock()
	}()
	ctx, cancel := context.WithTimeout(m.ctx, 90*time.Second)
	defer cancel()
	_, err, _ := m.videos.Do(key.VideoID, func() (any, error) {
		return nil, m.ensureVideo(ctx, key.VideoID)
	})
	if err == nil {
		err = m.db.ApplyPendingTVProgress(ctx, key)
	}
	if err != nil && !errors.Is(err, context.Canceled) {
		log.Warn().Err(err).Msg("TV progress saved; metadata or history update still pending")
	}
}

func (m *tvMetadataImporter) ensureVideo(ctx context.Context, videoID string) error {
	video, err := m.db.GetVideoByID(ctx, videoID)
	if err != nil && !database.IsErrNotFound(err) {
		return err
	}
	if video != nil {
		return nil
	}
	details, err := m.fetchVideo(ctx, videoID)
	if err != nil {
		return err
	}
	if details == nil || details.ID != videoID || strings.TrimSpace(details.ChannelID) == "" || strings.TrimSpace(details.Title) == "" || details.Type == youtube.VideoTypeFailed || details.Type == youtube.VideoTypePrivate {
		return fmt.Errorf("player returned unavailable or incomplete video metadata")
	}
	if err := m.ensureChannel(ctx, details.ChannelID, details.ChannelTitle); err != nil {
		return err
	}
	return UpdateVideoCache(ctx, m.db, details)
}

func (m *tvMetadataImporter) ensureChannel(ctx context.Context, channelID, title string) error {
	_, err, _ := m.channels.Do(channelID, func() (any, error) {
		existing, err := m.db.GetChannel(ctx, channelID)
		if err != nil && !database.IsErrNotFound(err) {
			return nil, err
		}
		if existing != nil && existing.Title != "" && existing.Thumbnail != "" {
			return nil, nil
		}
		m.mu.Lock()
		coolingDown := time.Now().Before(m.retryAfter["channel:"+channelID])
		m.mu.Unlock()
		var details *youtube.Channel
		if !coolingDown {
			details, err = m.fetchChannel(ctx, channelID)
			if err == nil && (details == nil || details.ID != channelID || strings.TrimSpace(details.Title) == "") {
				err = fmt.Errorf("channel page returned incomplete metadata")
			}
			if err != nil {
				details = nil
				m.cooldown("channel:" + channelID)
				log.Debug().Err(err).Str("channelID", channelID).Msg("using player channel metadata after channel page failure")
			}
		}
		// Re-read after the network request to preserve any richer metadata and
		// feed state another importer may have saved in the meantime.
		existing, err = m.db.GetChannel(ctx, channelID)
		if err != nil && !database.IsErrNotFound(err) {
			return nil, err
		}
		if existing == nil {
			existing = &models.Channel{ID: channelID, Title: strings.TrimSpace(title)}
			if existing.Title == "" {
				existing.Title = channelID
			}
		}
		if details != nil {
			existing.Title = details.Title
			if details.Description != "" {
				existing.Description = details.Description
			}
			if details.Thumbnail != "" {
				existing.Thumbnail = details.Thumbnail
			}
		}
		return nil, m.db.UpsertChannel(ctx, existing)
	})
	return err
}

func (m *tvMetadataImporter) cooldown(key string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	for key, until := range m.retryAfter {
		if !now.Before(until) {
			delete(m.retryAfter, key)
		}
	}
	m.retryAfter[key] = now.Add(time.Minute)
}

package server

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/cufee/feedlr-yt/internal/api/youtube"
	"github.com/cufee/feedlr-yt/internal/playback"
	"go.laravel.com/web"
)

type chapterCacheEntry struct {
	timeline youtube.VideoTimeline
	retryAt  time.Time
	expires  time.Time
}

type chapterFlight struct {
	done     chan struct{}
	timeline youtube.VideoTimeline
}

// The cache bounds both stored metadata and simultaneous upstream requests.
// A short failure TTL lets temporary blocks recover without retry storms.
type chapterCache struct {
	ctx     context.Context
	mu      sync.Mutex
	entries map[string]chapterCacheEntry
	flights map[string]*chapterFlight
	load    func(context.Context, string, float64, string) (youtube.VideoTimeline, error)
}

func newChapterCache(ctx context.Context, yt *youtube.Client) *chapterCache {
	return &chapterCache{
		ctx:     ctx,
		entries: make(map[string]chapterCacheEntry),
		flights: make(map[string]*chapterFlight),
		load: func(ctx context.Context, id string, duration float64, description string) (youtube.VideoTimeline, error) {
			if yt == nil {
				return youtube.VideoTimeline{}, errors.New("YouTube client unavailable")
			}
			return yt.GetVideoTimeline(ctx, id, duration)
		},
	}
}

func (cache *chapterCache) get(ctx context.Context, id string, duration float64, description string) youtube.VideoTimeline {
	cache.mu.Lock()
	now := time.Now()
	if entry := cache.entries[id]; entry.expires.After(now) && (entry.retryAt.IsZero() || entry.retryAt.After(now)) {
		cache.mu.Unlock()
		return entry.timeline
	}
	fallback := func() youtube.VideoTimeline {
		cached := cache.peek(id)
		if len(cached.Chapters) == 0 {
			cached.Chapters = youtube.ChaptersFromDescription(id, description, duration)
		}
		return cached
	}
	flight, ok := cache.flights[id]
	if !ok {
		if len(cache.flights) >= 8 {
			cache.mu.Unlock()
			return fallback()
		}
		flight = &chapterFlight{done: make(chan struct{})}
		cache.flights[id] = flight
		go cache.fetch(id, duration, description, flight)
	}
	cache.mu.Unlock()
	select {
	case <-ctx.Done():
		return fallback()
	case <-flight.done:
		return flight.timeline
	}
}

func (cache *chapterCache) fetch(id string, duration float64, description string, flight *chapterFlight) {
	ctx, cancel := context.WithTimeout(cache.ctx, 8*time.Second)
	defer cancel()
	timeline, err := cache.load(ctx, id, duration, description)
	if len(timeline.Chapters) == 0 {
		timeline.Chapters = youtube.ChaptersFromDescription(id, description, duration)
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	now := time.Now()
	previous, cached := cache.entries[id]
	entry := chapterCacheEntry{timeline: timeline, expires: now.Add(6 * time.Hour)}
	if err != nil || timeline.ChaptersUnconfirmed {
		entry.retryAt = now.Add(time.Minute)
		// A second empty page likely means the video has no chapters.
		if timeline.ChaptersUnconfirmed && previous.timeline.ChaptersUnconfirmed {
			entry.retryAt = now.Add(time.Hour)
		}
		if timeline.Storyboard == nil {
			entry.expires = entry.retryAt
			if !errors.Is(err, youtube.ErrUnavailable) && previous.expires.After(now) && previous.timeline.Storyboard != nil {
				entry.timeline.Storyboard = previous.timeline.Storyboard
				entry.expires = previous.expires
			}
		}
	} else if len(timeline.Chapters) == 0 && timeline.Storyboard == nil {
		entry.expires = now.Add(time.Hour)
	}
	if !cached && len(cache.entries) >= 256 {
		var oldestID string
		var oldest time.Time
		for key, entry := range cache.entries {
			if oldestID == "" || entry.expires.Before(oldest) {
				oldestID, oldest = key, entry.expires
			}
		}
		delete(cache.entries, oldestID)
	}
	cache.entries[id] = entry
	flight.timeline = entry.timeline
	delete(cache.flights, id)
	close(flight.done)
}

func (cache *chapterCache) peek(id string) youtube.VideoTimeline {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	entry := cache.entries[id]
	if !entry.expires.After(time.Now()) {
		return youtube.VideoTimeline{}
	}
	return entry.timeline
}

type chapterThumbnailClient interface {
	GetChapterThumbnail(context.Context, string) ([]byte, string, error)
}

func (m *Media) chapters(r *web.Request) *web.Response {
	id := r.PathValue("id")
	if !playback.ValidVideoID(id) {
		return mediaStatus(http.StatusBadRequest)
	}
	ctx, cancel := context.WithTimeout(r.Context(), 9*time.Second)
	defer cancel()
	video, err := m.db.GetVideoByID(ctx, id)
	if err != nil || video == nil {
		return web.JSON(map[string]string{"error": "video_unavailable"}).WithStatus(http.StatusServiceUnavailable)
	}
	if youtube.VideoType(video.Type) == youtube.VideoTypePodcastEpisode {
		return mediaStatus(http.StatusBadRequest)
	}
	timeline := m.cache.get(ctx, id, float64(video.Duration), video.Description)
	if timeline.Chapters == nil {
		timeline.Chapters = []youtube.Chapter{}
	}
	return web.JSON(timeline)
}

func (m *Media) thumbnail(r *web.Request) *web.Response {
	id := r.PathValue("id")
	index, err := strconv.Atoi(r.PathValue("index"))
	if !playback.ValidVideoID(id) || err != nil || index < 0 {
		return mediaStatus(http.StatusBadRequest)
	}
	chapters := m.cache.peek(id).Chapters
	if index >= len(chapters) {
		return mediaStatus(http.StatusNotFound)
	}
	var image youtube.ChapterThumbnail
	for _, candidate := range chapters[index].Thumbnails {
		if candidate.Width > image.Width {
			image = candidate
		}
	}
	if image.URL == "" {
		return mediaStatus(http.StatusNotFound)
	}
	return m.sendThumbnail(r, image.URL)
}

func (m *Media) storyboardThumbnail(r *web.Request) *web.Response {
	id := r.PathValue("id")
	index, err := strconv.Atoi(r.PathValue("index"))
	if !playback.ValidVideoID(id) || err != nil || index < 0 {
		return mediaStatus(http.StatusBadRequest)
	}
	storyboard := m.cache.peek(id).Storyboard
	if storyboard == nil || index >= len(storyboard.Sheets) || storyboard.Sheets[index] == "" {
		return mediaStatus(http.StatusNotFound)
	}
	return m.sendThumbnail(r, storyboard.Sheets[index])
}

func (m *Media) sendThumbnail(r *web.Request, imageURL string) *web.Response {
	if m.thumbnailClient == nil {
		return mediaStatus(http.StatusNotFound)
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	body, contentType, err := m.thumbnailClient.GetChapterThumbnail(ctx, imageURL)
	if err != nil {
		return mediaStatus(http.StatusBadGateway)
	}
	return &web.Response{Status: http.StatusOK, Body: body, Header: http.Header{
		"Content-Type": {contentType}, "X-Content-Type-Options": {"nosniff"}, "Cache-Control": {"private, max-age=3600"},
	}}
}

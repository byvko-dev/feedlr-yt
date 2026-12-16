package logic

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/aarondl/null/v9"
	"github.com/cufee/feedlr-yt/internal/database"
	"github.com/cufee/feedlr-yt/internal/database/models"
	"github.com/cufee/feedlr-yt/internal/types"
	"github.com/lucsky/cuid"
	"golang.org/x/sync/errgroup"
)

const WatchLaterSlug = "watch-later"

var ErrSyncTooSoon = errors.New("playlist was synced recently")

type PlaylistPageProps struct {
	Playlist models.PlaylistSummary
	Videos   []types.VideoProps
}

func (l *Library) GetWatchLaterVideos(ctx context.Context, userID string, limit, offset int) ([]types.VideoProps, bool, error) {
	playlist, err := l.DB.GetPlaylistBySlug(ctx, userID, WatchLaterSlug)
	if database.IsErrNotFound(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("get watch later playlist: %w", err)
	}
	playlist.Items, err = l.DB.GetWatchLaterItems(ctx, playlist.ID, limit+1, offset)
	if err != nil {
		return nil, false, fmt.Errorf("get watch later items: %w", err)
	}
	hasMore := len(playlist.Items) > limit
	if hasMore {
		playlist.Items = playlist.Items[:limit]
	}
	views, err := l.playlistViews(ctx, playlist)
	if err != nil {
		return nil, false, err
	}
	return playlistVideos(playlist.Items, views, true), hasMore, nil
}

func (l *Library) GetWatchLaterVideoIDs(ctx context.Context, userID string) (map[string]bool, error) {
	playlist, err := l.DB.GetPlaylistBySlug(ctx, userID, WatchLaterSlug)
	if database.IsErrNotFound(err) {
		return map[string]bool{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get watch later playlist: %w", err)
	}
	videoIDs, err := l.DB.GetPlaylistVideoIDs(ctx, playlist.ID)
	if err != nil {
		return nil, fmt.Errorf("get watch later items: %w", err)
	}
	ids := make(map[string]bool, len(videoIDs))
	for _, id := range videoIDs {
		ids[id] = true
	}
	return ids, nil
}

func (l *Library) GetPlaylistPageProps(ctx context.Context, playlist *models.Playlist) (*PlaylistPageProps, error) {
	items, err := l.DB.GetPlaylistItems(ctx, playlist.ID)
	if err != nil {
		return nil, fmt.Errorf("get playlist items: %w", err)
	}
	playlist.Items = items
	views, err := l.playlistViews(ctx, playlist)
	if err != nil {
		return nil, err
	}
	return &PlaylistPageProps{
		Playlist: playlistProps(playlist, views),
		Videos:   playlistVideos(playlist.Items, views, false),
	}, nil
}

func (l *Library) playlistViews(ctx context.Context, playlist *models.Playlist) (map[string]*models.View, error) {
	if len(playlist.Items) == 0 {
		return nil, nil
	}
	ids := make([]string, len(playlist.Items))
	for i, item := range playlist.Items {
		ids[i] = item.VideoID
	}
	return l.GetUserViews(ctx, playlist.UserID, ids...)
}

// Count and progress include hidden items. Only known durations contribute
// to the watch time, and each item's contribution is capped at its duration.
func playlistProps(playlist *models.Playlist, views map[string]*models.View) models.PlaylistSummary {
	items := playlist.Items
	var thumbnail string
	if len(items) > 0 {
		thumbnail = items[0].VideoID
	}
	var watched, total int64
	for _, item := range items {
		if item.Video == nil || item.Video.Duration <= 0 {
			continue
		}
		duration := item.Video.Duration
		total += duration
		if view := views[item.VideoID]; view != nil {
			watched += min(max(view.Progress, 0), duration)
		}
	}
	progress := 0
	if total > 0 {
		progress = int(watched * 100 / total)
	}
	return models.PlaylistSummary{
		ID: playlist.ID, Name: playlist.Name, Description: playlist.Description, Slug: playlist.Slug,
		VideoCount: len(items), Progress: progress, ThumbnailVideoID: thumbnail,
		YouTubePlaylistID: playlist.YoutubePlaylistID.String, UpdatedAt: playlist.UpdatedAt,
	}
}

func playlistVideos(items []models.PlaylistItem, views map[string]*models.View, watchLater bool) []types.VideoProps {
	var videos []types.VideoProps
	for _, item := range items {
		if item.Video == nil {
			continue
		}
		video := videoProps(item.Video)
		video.InWatchLater = watchLater
		if view := views[item.VideoID]; view != nil {
			video.Progress = int(view.Progress)
			video.Hidden = view.Hidden.Bool
		}
		if watchLater || !video.Hidden {
			videos = append(videos, video)
		}
	}
	return videos
}

func (l *Library) CreateUserPlaylist(ctx context.Context, userID, name, description string) (*models.Playlist, error) {
	return l.createPlaylist(ctx, userID, name, description, null.String{})
}

func (l *Library) CreateImportedPlaylist(ctx context.Context, userID, name, description, youtubePlaylistID string) (*models.Playlist, error) {
	if strings.TrimSpace(name) == "" {
		name = "Imported Playlist"
	}
	return l.createPlaylist(ctx, userID, name, description, null.StringFrom(youtubePlaylistID))
}

func (l *Library) createPlaylist(ctx context.Context, userID, name, description string, youtubeID null.String) (*models.Playlist, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, errors.New("playlist name is required")
	}
	slug := regexp.MustCompile(`[^a-z0-9-]+`).ReplaceAllString(strings.ToLower(name), "-")
	slug = strings.Trim(slug, "-")
	if slug == "" {
		slug = "playlist"
	}
	playlist := &models.Playlist{
		UserID:            userID,
		Name:              name,
		Description:       strings.TrimSpace(description),
		Slug:              slug[:min(len(slug), 40)] + "-" + cuid.New()[:8],
		YoutubePlaylistID: youtubeID,
	}
	if err := l.DB.CreatePlaylist(ctx, playlist); err != nil {
		return nil, fmt.Errorf("create playlist: %w", err)
	}
	return playlist, nil
}

var ErrPlaylistDestinationMissing = errors.New("playlist destination no longer exists")

func (l *Library) ImportYouTubePlaylist(ctx context.Context, userID, youtubePlaylistID string) (*models.Playlist, error) {
	if l.YouTube == nil {
		return nil, errors.New("youtube client is unavailable")
	}
	title, description, err := l.YouTube.GetPlaylistMetadataContext(ctx, youtubePlaylistID)
	if err != nil {
		return nil, fmt.Errorf("fetch YouTube playlist metadata: %w", err)
	}
	runes := []rune(strings.TrimSpace(description))
	description = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\r' {
			return -1
		}
		return r
	}, string(runes[:min(500, len(runes))]))
	playlist, err := l.CreateImportedPlaylist(ctx, userID, title, description, youtubePlaylistID)
	if err != nil {
		return nil, err
	}
	_, err = l.importPlaylistItems(ctx, playlist, nil)
	if errors.Is(err, ErrPlaylistDestinationMissing) {
		return nil, err
	}
	if err != nil {
		return playlist, fmt.Errorf("playlist import was incomplete: %w", err)
	}
	return playlist, nil
}

func (l *Library) SyncYouTubePlaylist(ctx context.Context, playlist *models.Playlist) (int, error) {
	if !playlist.YoutubePlaylistID.Valid || playlist.YoutubePlaylistID.String == "" {
		return 0, errors.New("playlist is not imported from YouTube")
	}
	existing, err := l.DB.GetPlaylistVideoIDs(ctx, playlist.ID)
	if err != nil {
		return 0, fmt.Errorf("get existing playlist items: %w", err)
	}
	// Empty playlists can retry a failed initial import immediately.
	if len(existing) > 0 && time.Since(playlist.UpdatedAt) < time.Hour {
		return 0, ErrSyncTooSoon
	}
	added, err := l.importPlaylistItems(ctx, playlist, existing)
	if err != nil {
		return added, fmt.Errorf("playlist synchronization was incomplete: %w", err)
	}
	return added, nil
}

func (l *Library) importPlaylistItems(ctx context.Context, playlist *models.Playlist, existing []string) (int, error) {
	if l.YouTube == nil {
		return 0, errors.New("youtube client is unavailable")
	}
	ids, err := l.YouTube.GetAllPlaylistVideoIDsContext(ctx, playlist.YoutubePlaylistID.String, 500)
	if err != nil {
		return 0, fmt.Errorf("fetch YouTube playlist videos: %w", err)
	}
	seen := make(map[string]bool, len(existing)+len(ids))
	for _, id := range existing {
		seen[id] = true
	}
	// Each worker owns its remote index. Never hold the playlist lock during a fetch.
	cached := make([]string, len(ids))
	var group errgroup.Group
	group.SetLimit(5)
	for i, id := range ids {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		group.Go(func() error {
			if err := l.EnsureVideoCached(ctx, id); err != nil {
				return fmt.Errorf("cache playlist video %s: %w", id, err)
			}
			cached[i] = id
			return nil
		})
	}
	cacheErr := group.Wait()
	cached = slices.DeleteFunc(cached, func(id string) bool { return id == "" })
	added, err := l.DB.AppendImportedPlaylistItems(ctx, playlist, cached, cacheErr == nil)
	// Only the destination write can establish that the local playlist disappeared.
	if database.IsErrNotFound(err) {
		return 0, fmt.Errorf("%w: %w", ErrPlaylistDestinationMissing, err)
	}
	return added, errors.Join(cacheErr, err)
}

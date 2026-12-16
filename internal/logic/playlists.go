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
	Playlist types.PlaylistProps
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
	items, err := l.DB.GetPlaylistItems(ctx, playlist.ID,
		database.PlaylistItem.Limit(limit+1), database.PlaylistItem.Offset(offset),
		database.PlaylistItem.WithVideo(), database.PlaylistItem.WithChannel())
	if err != nil {
		return nil, false, fmt.Errorf("get watch later items: %w", err)
	}
	hasMore := len(items) > limit
	if hasMore {
		items = items[:limit]
	}
	views, err := l.playlistViews(ctx, userID, items)
	if err != nil {
		return nil, false, err
	}
	return playlistVideos(items, views, true), hasMore, nil
}

func (l *Library) GetWatchLaterVideoIDs(ctx context.Context, userID string) (map[string]bool, error) {
	playlist, err := l.DB.GetPlaylistBySlug(ctx, userID, WatchLaterSlug)
	if database.IsErrNotFound(err) {
		return map[string]bool{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get watch later playlist: %w", err)
	}
	items, err := l.DB.GetPlaylistItems(ctx, playlist.ID)
	if err != nil {
		return nil, fmt.Errorf("get watch later items: %w", err)
	}
	ids := make(map[string]bool, len(items))
	for _, item := range items {
		ids[item.VideoID] = true
	}
	return ids, nil
}

func (l *Library) GetUserPlaylistsProps(ctx context.Context, userID string) ([]types.PlaylistProps, error) {
	playlists, err := l.DB.GetUserPlaylists(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("get user playlists: %w", err)
	}
	result := make([]types.PlaylistProps, 0, len(playlists))
	for _, playlist := range playlists {
		items, err := l.DB.GetPlaylistItems(ctx, playlist.ID, database.PlaylistItem.OrderByPosition(), database.PlaylistItem.WithVideo())
		if err != nil {
			// A failed progress lookup should not prevent opening the player.
			count, _ := l.DB.GetPlaylistItemCount(ctx, playlist.ID)
			thumbnail, _ := l.DB.GetPlaylistFirstVideoID(ctx, playlist.ID)
			result = append(result, types.PlaylistModelToProps(playlist, int(count), 0, thumbnail))
			continue
		}
		views, _ := l.playlistViews(ctx, userID, items)
		result = append(result, playlistProps(playlist, items, views))
	}
	return result, nil
}

func (l *Library) GetPlaylistPageProps(ctx context.Context, userID, playlistID string) (*PlaylistPageProps, error) {
	playlist, err := l.DB.GetPlaylistByID(ctx, playlistID)
	if err != nil {
		return nil, fmt.Errorf("get playlist: %w", err)
	}
	if playlist.UserID != userID {
		return nil, errors.New("playlist not found")
	}
	items, err := l.DB.GetPlaylistItems(ctx, playlistID, database.PlaylistItem.OrderByPosition(),
		database.PlaylistItem.WithVideo(), database.PlaylistItem.WithChannel())
	if err != nil {
		return nil, fmt.Errorf("get playlist items: %w", err)
	}
	views, err := l.playlistViews(ctx, userID, items)
	if err != nil {
		return nil, err
	}
	return &PlaylistPageProps{
		Playlist: playlistProps(playlist, items, views),
		Videos:   playlistVideos(items, views, false),
	}, nil
}

func (l *Library) playlistViews(ctx context.Context, userID string, items []*models.PlaylistItem) (map[string]*models.View, error) {
	if len(items) == 0 {
		return nil, nil
	}
	ids := make([]string, len(items))
	for i, item := range items {
		ids[i] = item.VideoID
	}
	views, err := l.GetUserViews(ctx, userID, ids...)
	if database.IsErrNotFound(err) {
		return nil, nil
	}
	return views, err
}

// Count and progress include hidden items. Only known durations contribute
// to the watch time, and each item's contribution is capped at its duration.
func playlistProps(playlist *models.Playlist, items []*models.PlaylistItem, views map[string]*models.View) types.PlaylistProps {
	var thumbnail string
	if len(items) > 0 {
		thumbnail = items[0].VideoID
	}
	var watched, total int64
	for _, item := range items {
		if item.R == nil || item.R.Video == nil || item.R.Video.Duration <= 0 {
			continue
		}
		duration := item.R.Video.Duration
		total += duration
		if view := views[item.VideoID]; view != nil {
			watched += min(max(view.Progress, 0), duration)
		}
	}
	progress := 0
	if total > 0 {
		progress = int(watched * 100 / total)
	}
	return types.PlaylistModelToProps(playlist, len(items), progress, thumbnail)
}

func playlistVideos(items []*models.PlaylistItem, views map[string]*models.View, watchLater bool) []types.VideoProps {
	var videos []types.VideoProps
	for _, item := range items {
		if item.R == nil || item.R.Video == nil {
			continue
		}
		video := videoProps(item.R.Video)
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

func (l *Library) GetVideoPlaylistMembership(ctx context.Context, userID, videoID string) (map[string]bool, error) {
	playlists, err := l.DB.GetUserPlaylists(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("get user playlists: %w", err)
	}
	result := make(map[string]bool, len(playlists))
	for _, playlist := range playlists {
		if present, err := l.DB.IsVideoInPlaylist(ctx, playlist.ID, videoID); err == nil && present {
			result[playlist.ID] = true
		}
	}
	return result, nil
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

func (l *Library) editablePlaylist(ctx context.Context, userID, playlistID string) (*models.Playlist, error) {
	playlist, err := l.DB.GetPlaylistByID(ctx, playlistID)
	if err != nil {
		return nil, fmt.Errorf("get playlist: %w", err)
	}
	if playlist.UserID != userID || playlist.System {
		return nil, errors.New("cannot modify this playlist")
	}
	return playlist, nil
}

func (l *Library) UpdateUserPlaylist(ctx context.Context, userID, playlistID, name, description string) error {
	playlist, err := l.editablePlaylist(ctx, userID, playlistID)
	if err != nil {
		return err
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return errors.New("playlist name is required")
	}
	playlist.Name = name
	playlist.Description = strings.TrimSpace(description)
	playlist.UpdatedAt = time.Now()
	return l.DB.UpdatePlaylist(ctx, playlist)
}

func (l *Library) DeleteUserPlaylist(ctx context.Context, userID, playlistID string) error {
	if _, err := l.editablePlaylist(ctx, userID, playlistID); err != nil {
		return err
	}
	return l.DB.DeletePlaylist(ctx, playlistID)
}

func (l *Library) MovePlaylistItem(ctx context.Context, userID, playlistID, videoID, direction string) error {
	if _, err := l.editablePlaylist(ctx, userID, playlistID); err != nil {
		return err
	}
	return l.DB.SwapPlaylistItemPositions(ctx, playlistID, videoID, direction)
}

func (l *Library) ImportYouTubePlaylist(ctx context.Context, userID, youtubePlaylistID string) (string, error) {
	if l.YouTube == nil {
		return "", errors.New("youtube client is unavailable")
	}
	title, description, err := l.YouTube.GetPlaylistMetadataContext(ctx, youtubePlaylistID)
	if err != nil {
		return "", fmt.Errorf("fetch YouTube playlist metadata: %w", err)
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
		return "", err
	}
	_, err = l.importPlaylistItems(ctx, playlist, nil)
	if err != nil {
		return playlist.ID, fmt.Errorf("playlist import was incomplete: %w", err)
	}
	return playlist.ID, nil
}

func (l *Library) SyncYouTubePlaylist(ctx context.Context, userID, playlistID string) (int, error) {
	playlist, err := l.editablePlaylist(ctx, userID, playlistID)
	if err != nil {
		return 0, err
	}
	if !playlist.YoutubePlaylistID.Valid || playlist.YoutubePlaylistID.String == "" {
		return 0, errors.New("playlist is not imported from YouTube")
	}
	items, err := l.DB.GetPlaylistItems(ctx, playlistID)
	if err != nil {
		return 0, fmt.Errorf("get existing playlist items: %w", err)
	}
	// Empty playlists can retry a failed initial import immediately.
	if len(items) > 0 && time.Since(playlist.UpdatedAt) < time.Hour {
		return 0, ErrSyncTooSoon
	}
	added, err := l.importPlaylistItems(ctx, playlist, items)
	if err != nil {
		return added, fmt.Errorf("playlist synchronization was incomplete: %w", err)
	}
	return added, nil
}

func (l *Library) importPlaylistItems(ctx context.Context, playlist *models.Playlist, existing []*models.PlaylistItem) (int, error) {
	if l.YouTube == nil {
		return 0, errors.New("youtube client is unavailable")
	}
	ids, err := l.YouTube.GetAllPlaylistVideoIDsContext(ctx, playlist.YoutubePlaylistID.String, 500)
	if err != nil {
		return 0, fmt.Errorf("fetch YouTube playlist videos: %w", err)
	}
	seen := make(map[string]bool, len(existing)+len(ids))
	for _, item := range existing {
		seen[item.VideoID] = true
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
	added, err := l.DB.AppendImportedPlaylistItems(ctx, playlist.ID, cached, cacheErr == nil)
	return added, errors.Join(cacheErr, err)
}

package logic

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/cufee/feedlr-yt/internal/api/sponsorblock"
	"github.com/cufee/feedlr-yt/internal/api/youtube"
	"github.com/cufee/feedlr-yt/internal/database"
	"github.com/cufee/feedlr-yt/internal/database/models"
	"github.com/cufee/feedlr-yt/internal/types"
	"github.com/rs/zerolog/log"
)

const (
	homeFeedFetchWindow = 96
	homeFeedLimit       = 36
)

// GetUserVideosProps builds the shared home and YouTube sync feed from local data.
func GetUserVideosProps(ctx context.Context, db database.Client, userID string) (*types.UserVideoFeedProps, error) {
	l := Library{DB: db}
	channels, err := l.GetUserSubscribedChannels(ctx, userID)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]types.ChannelProps, len(channels))
	ids := make([]string, len(channels))
	for i, channel := range channels {
		byID[channel.ID] = channel
		ids[i] = channel.ID
	}
	videos, err := l.GetChannelVideos(ctx, homeFeedFetchWindow, ids...)
	if err != nil {
		return nil, err
	}
	filtered := videos[:0]
	for _, video := range videos {
		video.Channel = byID[video.Channel.ID]
		if matchesFilter(video.Type, video.Channel.VideoFilter) {
			filtered = append(filtered, video)
		}
	}
	if err := l.applyUserViews(ctx, userID, filtered); err != nil {
		return nil, err
	}
	watchLater, _ := l.GetWatchLaterVideoIDs(ctx, userID)
	feed := &types.UserVideoFeedProps{}
	for _, video := range filtered {
		if video.Hidden {
			continue
		}
		video.InWatchLater = watchLater[video.ID]
		// Any playback belongs after untouched items, even with unknown duration.
		if video.Progress > 0 {
			feed.Watched = append(feed.Watched, video)
		} else {
			feed.New = append(feed.New, video)
		}
	}
	feed.New = feed.New[:min(len(feed.New), homeFeedLimit)]
	feed.Watched = feed.Watched[:min(len(feed.Watched), homeFeedLimit-len(feed.New))]
	return feed, nil
}

func (l *Library) GetChannelVideos(ctx context.Context, limit int, channelIDs ...string) ([]types.VideoProps, error) {
	if len(channelIDs) == 0 {
		return nil, nil
	}
	channels, err := l.DB.GetChannels(ctx, database.Channel.ID(channelIDs...), database.Channel.WithVideos(limit))
	if err != nil && !database.IsErrNotFound(err) {
		return nil, fmt.Errorf("get channel videos: %w", err)
	}
	var videos []types.VideoProps
	for _, channel := range channels {
		if channel.R == nil {
			continue
		}
		props := types.ChannelModelToProps(channel)
		for _, video := range channel.R.Videos {
			videos = append(videos, types.VideoModelToProps(video, props))
		}
	}
	slices.SortFunc(videos, func(a, b types.VideoProps) int {
		return cmp.Or(b.PublishedAt.Compare(a.PublishedAt), b.CreatedAt.Compare(a.CreatedAt), cmp.Compare(b.ID, a.ID))
	})
	if limit > 0 && len(videos) > limit {
		videos = videos[:limit]
	}
	return videos, nil
}

func (l *Library) GetChannelVideosFiltered(ctx context.Context, limit int, filter types.VideoFilter, channelID string) ([]types.VideoProps, error) {
	opts := []database.VideoQuery{database.Video.Channel(channelID), database.Video.Limit(limit), database.Video.WithChannel()}
	switch filter {
	case types.VideoFilterVideos:
		opts = append(opts, database.Video.TypeEq("video"))
	case types.VideoFilterStreams:
		opts = append(opts, database.Video.TypeEq("live_stream", "upcoming_stream", "stream_recording"))
	default:
		opts = append(opts, database.Video.TypeNot("private", "short"))
	}
	videos, err := l.DB.FindVideos(ctx, opts...)
	if err != nil && !database.IsErrNotFound(err) {
		return nil, fmt.Errorf("find channel videos: %w", err)
	}
	var props []types.VideoProps
	for _, video := range videos {
		props = append(props, videoProps(video))
	}
	slices.SortFunc(props, func(a, b types.VideoProps) int { return b.PublishedAt.Compare(a.PublishedAt) })
	return props, nil
}

func matchesFilter(kind youtube.VideoType, filter types.VideoFilter) bool {
	switch filter {
	case "", types.VideoFilterAll:
		return true
	case types.VideoFilterVideos:
		return kind == youtube.VideoTypeVideo
	case types.VideoFilterStreams:
		return kind == youtube.VideoTypeLiveStream || kind == youtube.VideoTypeUpcomingStream || kind == youtube.VideoTypeStreamRecording
	default:
		return kind != youtube.VideoTypePrivate && kind != youtube.VideoTypeShort
	}
}

func videoProps(video *models.Video) types.VideoProps {
	var channel types.ChannelProps
	if video.R != nil && video.R.Channel != nil {
		channel = types.ChannelModelToProps(video.R.Channel)
	}
	return types.VideoModelToProps(video, channel)
}

func (l *Library) GetRecentVideosProps(ctx context.Context, userID string, source types.MediaSource) ([]types.VideoProps, error) {
	var views []*models.View
	var err error
	switch source {
	case types.MediaSourcePodcasts, types.MediaSourceYouTube:
		exclude := source == types.MediaSourceYouTube
		views, err = l.DB.GetRecentUserViewsForVideoType(ctx, userID, string(youtube.VideoTypePodcastEpisode), exclude, 24)
	default:
		views, err = l.DB.GetRecentUserViews(ctx, userID, 24)
	}
	if err != nil && !database.IsErrNotFound(err) {
		return nil, fmt.Errorf("get recent views: %w", err)
	}
	if len(views) == 0 {
		return nil, nil
	}
	ids := make([]string, len(views))
	for i, view := range views {
		ids[i] = view.VideoID
	}
	videos, err := l.DB.FindVideos(ctx, database.Video.ID(ids...), database.Video.WithChannel())
	if err != nil {
		return nil, fmt.Errorf("find recent videos: %w", err)
	}
	byID := make(map[string]*models.Video, len(videos))
	for _, video := range videos {
		byID[video.ID] = video
	}
	// Keep the database's view order, including the tie-breaker on equal timestamps.
	var feed []types.VideoProps
	for _, view := range views {
		if video := byID[view.VideoID]; video != nil {
			props := videoProps(video)
			props.Progress = int(view.Progress)
			feed = append(feed, props)
		}
	}
	return feed, nil
}

func (l *Library) GetUserViews(ctx context.Context, userID string, videos ...string) (map[string]*models.View, error) {
	views, err := l.DB.GetUserViews(ctx, userID, videos...)
	if err != nil {
		return nil, fmt.Errorf("get user views: %w", err)
	}
	byID := make(map[string]*models.View, len(views))
	for _, view := range views {
		byID[view.VideoID] = view
	}
	return byID, nil
}

func (l *Library) applyUserViews(ctx context.Context, userID string, videos []types.VideoProps) error {
	if len(videos) == 0 {
		return nil
	}
	ids := make([]string, len(videos))
	for i, video := range videos {
		ids[i] = video.ID
	}
	views, err := l.GetUserViews(ctx, userID, ids...)
	if err != nil {
		return err
	}
	for i, video := range videos {
		if view := views[video.ID]; view != nil {
			videos[i].Hidden = view.Hidden.Bool
			videos[i].Progress = int(view.Progress)
		}
	}
	return nil
}

func (l *Library) UpdateViewProgress(ctx context.Context, userID, videoID string, progress int) (int, error) {
	state, err := l.DB.PatchViewState(ctx, userID, videoID, database.ViewStatePatch{Progress: &progress})
	return state.Progress, err
}

func (l *Library) GetVideoByID(ctx context.Context, id string) (types.VideoProps, error) {
	video, err := l.DB.GetVideoByID(ctx, id, database.Video.WithChannel())
	if err != nil && !database.IsErrNotFound(err) {
		return types.VideoProps{}, fmt.Errorf("get video: %w", err)
	}
	if video != nil && video.R != nil && video.R.Channel != nil {
		return videoProps(video), nil
	}
	details, channel, err := l.fetchVideo(ctx, id)
	if err != nil {
		return types.VideoProps{}, err
	}
	details.Title = resolveVideoTitle(details.Title, "", details.ID, details.Type)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = UpdateVideoCache(ctx, l.DB, details)
	}()
	return types.VideoProps{Video: details.Video, Channel: types.ChannelModelToProps(channel)}, nil
}

func (l *Library) fetchVideo(ctx context.Context, id string) (*youtube.VideoDetails, *models.Channel, error) {
	if l.YouTube == nil {
		return nil, nil, errors.New("youtube client is unavailable")
	}
	details, err := l.YouTube.GetVideoPlayerDetailsContext(ctx, id)
	if err != nil {
		return nil, nil, fmt.Errorf("fetch video details: %w", err)
	}
	if details.ChannelID == "" {
		return nil, nil, errors.New("video details missing channel id")
	}
	channel, _, err := l.CacheChannel(ctx, details.ChannelID)
	if err != nil {
		return nil, nil, fmt.Errorf("cache video channel: %w", err)
	}
	return details, channel, nil
}

// EnsureVideoCached waits for the write before callers create dependent rows.
func (l *Library) EnsureVideoCached(ctx context.Context, videoID string) error {
	_, err := l.DB.GetVideoByID(ctx, videoID)
	if err == nil {
		return nil
	}
	if !database.IsErrNotFound(err) {
		return fmt.Errorf("check cached video: %w", err)
	}
	details, _, err := l.fetchVideo(ctx, videoID)
	if err != nil {
		return err
	}
	return UpdateVideoCache(ctx, l.DB, details)
}

func UpdateVideoCache(ctx context.Context, db database.VideosClient, video *youtube.VideoDetails) error {
	existing, err := db.GetVideoByID(ctx, video.ID)
	if err != nil && !database.IsErrNotFound(err) {
		return err
	}
	// Degraded responses must not erase known durations, types or titles.
	kind, duration := video.Type, int64(video.Duration)
	var title string
	if existing != nil {
		title = existing.Title
		if duration == 0 && existing.Duration > 0 {
			duration = existing.Duration
		}
		if kind == youtube.VideoTypeFailed || (kind == youtube.VideoTypeVideo && existing.Type == string(youtube.VideoTypeShort)) {
			kind = youtube.VideoType(existing.Type)
		}
	}
	return db.UpsertVideos(ctx, &models.Video{
		ID:          video.ID,
		ChannelID:   video.ChannelID,
		Title:       resolveVideoTitle(video.Title, title, video.ID, kind),
		Type:        string(kind),
		PublishedAt: video.PublishedAt,
		Description: video.Description,
		Duration:    duration,
		Private:     video.Type == youtube.VideoTypePrivate,
	})
}

type GetPlayerOptions struct {
	WithProgress bool
	WithSegments bool
}

func (l *Library) GetPlayerPropsWithOpts(ctx context.Context, userID, videoID string, opts ...GetPlayerOptions) (types.VideoPlayerProps, error) {
	var options GetPlayerOptions
	if len(opts) > 0 {
		options = opts[0]
	}
	video, err := l.GetVideoByID(ctx, videoID)
	if err != nil {
		return types.VideoPlayerProps{}, err
	}
	player := types.VideoPlayerProps{Authenticated: userID != "", Video: video, PlayerVolumeLevel: 100}
	var settings types.SettingsPageProps
	if player.Authenticated {
		settings, err = GetUserSettings(ctx, l.DB, userID)
		if err != nil {
			return player, err
		}
		player.PlayerVolumeLevel = settings.PlayerVolume
	} else {
		settings = defaultSettings()
	}
	if options.WithProgress {
		views, err := l.GetUserViews(ctx, userID, videoID)
		if err != nil && !database.IsErrNotFound(err) {
			return types.VideoPlayerProps{}, err
		}
		if view := views[videoID]; view != nil {
			player.Video.Hidden = view.Hidden.Bool
			player.Video.Progress = int(view.Progress)
		}
	}

	if video.IsPodcast() {
		player.PodcastSegments.Status = "idle"
		if player.Authenticated && settings.PodcastSegments.Enabled {
			player.PodcastSegments = l.podcastPlayerSegments(ctx, videoID, settings.PodcastSegments.SelectedCategories)
		}
		return player, nil
	}
	if !options.WithSegments || !settings.SponsorBlock.SponsorBlockEnabled || l.Sponsor == nil {
		return player, nil
	}
	var categories []sponsorblock.Category
	for _, category := range sponsorblock.AvailableCategories {
		if slices.Contains(settings.SponsorBlock.SelectedSponsorBlockCategories, category.Value) {
			categories = append(categories, category)
		}
	}
	if len(categories) == 0 {
		return player, nil
	}
	segments, err := l.Sponsor.GetVideoSegmentsContext(ctx, videoID, categories...)
	if err != nil {
		log.Warn().Err(err).Str("videoID", videoID).Msg("failed to get sponsorblock segments")
		return player, nil
	}
	if err := player.AddSegments(segments...); err != nil {
		return player, fmt.Errorf("add sponsorblock segments: %w", err)
	}
	return player, nil
}

func (l *Library) podcastPlayerSegments(ctx context.Context, videoID string, categories []string) types.PodcastSegmentAnalysisProps {
	status, err := l.GetPodcastSegmentStatus(ctx, videoID)
	if err != nil {
		return types.PodcastSegmentAnalysisProps{Enabled: true, Status: database.PodcastSegmentFailed, Error: "request_failed"}
	}
	props := types.PodcastSegmentAnalysisProps{
		Enabled: true, Status: status.Status, Phase: status.Phase, Error: status.Error, Source: status.Source,
		TranscriptReady: status.TranscriptReady, HasSegments: len(status.Segments) > 0, DurationMS: status.DurationMS,
	}
	for _, segment := range status.Segments {
		if slices.Contains(categories, segment.Category) {
			props.Segments = append(props.Segments, types.PodcastSegmentProps{
				Category: segment.Category, StartMS: segment.StartMS, EndMS: segment.EndMS,
				StartText: segment.StartText, EndText: segment.EndText,
				Brand: segment.Brand, Reason: segment.Reason, Skippable: true,
			})
		}
	}
	return props
}

func VideoIDFromURL(link string) (string, bool) {
	parsed, err := url.Parse(link)
	if err != nil {
		return "", false
	}
	id := parsed.Query().Get("v")
	if id == "" {
		id = parsed.Path[strings.LastIndexByte(parsed.Path, '/')+1:]
	}
	id = strings.Trim(id, " ")
	if matched, _ := regexp.MatchString(`^[a-zA-Z0-9_-]{5,}$`, id); !matched {
		return "", false
	}
	return id, true
}

func PlaylistIDFromURL(link string) (string, bool) {
	link = strings.TrimSpace(link)
	parsed, err := url.Parse(link)
	if err != nil {
		return "", false
	}
	id := strings.TrimSpace(cmp.Or(parsed.Query().Get("list"), link))
	if matched, _ := regexp.MatchString(`^[a-zA-Z0-9_-]{10,}$`, id); !matched {
		return "", false
	}
	return id, true
}

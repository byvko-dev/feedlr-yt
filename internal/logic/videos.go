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
	subs, err := db.UserSubscriptions(ctx, userID)
	if err != nil {
		return nil, err
	}
	filters := make(map[string]types.VideoFilter, len(subs))
	ids := make([]string, len(subs))
	for i, sub := range subs {
		filters[sub.ChannelID] = types.VideoFilter(sub.VideoFilter)
		ids[i] = sub.ChannelID
	}
	videos, err := l.channelVideos(ctx, homeFeedFetchWindow, types.VideoFilterAll, ids...)
	if err != nil {
		return nil, err
	}
	// Keep the feed's bytewise ID tie-breaker even on locale-aware databases.
	slices.SortFunc(videos, func(a, b types.VideoProps) int {
		return cmp.Or(b.PublishedAt.Compare(a.PublishedAt), b.CreatedAt.Compare(a.CreatedAt), cmp.Compare(b.ID, a.ID))
	})
	filtered := videos[:0]
	for _, video := range videos {
		if matchesFilter(video.Type, filters[video.Channel.ID]) {
			filtered = append(filtered, video)
		}
	}
	if err := l.applyUserViews(ctx, userID, filtered); err != nil {
		return nil, err
	}
	feed := &types.UserVideoFeedProps{}
	for _, video := range filtered {
		if video.Hidden {
			continue
		}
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

func (l *Library) channelVideos(ctx context.Context, limit int, filter types.VideoFilter, channelIDs ...string) ([]types.VideoProps, error) {
	videos, err := l.DB.GetChannelVideos(ctx, channelIDs, string(filter), limit)
	if err != nil {
		return nil, fmt.Errorf("find channel videos: %w", err)
	}
	props := make([]types.VideoProps, len(videos))
	for i, video := range videos {
		props[i] = videoProps(video)
	}
	return props, nil
}

func matchesFilter(kind youtube.VideoType, filter types.VideoFilter) bool {
	switch filter {
	case types.VideoFilterVideos:
		return kind == youtube.VideoTypeVideo
	case types.VideoFilterStreams:
		return kind == youtube.VideoTypeLiveStream || kind == youtube.VideoTypeUpcomingStream || kind == youtube.VideoTypeStreamRecording
	default:
		return kind != youtube.VideoTypePrivate && kind != youtube.VideoTypeShort && kind != youtube.VideoTypeFailed
	}
}

func videoProps(video *models.Video) types.VideoProps {
	var channel types.ChannelProps
	if video.Channel != nil {
		channel = types.ChannelModelToProps(video.Channel)
	}
	return types.VideoModelToProps(video, channel)
}

func (l *Library) GetRecentVideosProps(ctx context.Context, userID string, source types.MediaSource, limit, offset int) ([]types.VideoProps, bool, error) {
	views, err := l.DB.GetRecentUserViews(ctx, userID, string(source), limit+1, offset)
	if err != nil {
		return nil, false, fmt.Errorf("get recent views: %w", err)
	}
	hasMore := len(views) > limit
	if hasMore {
		views = views[:limit]
	}
	feed := make([]types.VideoProps, len(views))
	for i, view := range views {
		if view.Video != nil {
			feed[i] = videoProps(view.Video)
		} else if view.ID == "" {
			feed[i].Video = youtube.Video{ID: view.VideoID, Type: youtube.VideoTypeVideo}
		} else {
			return nil, false, fmt.Errorf("missing video for view %s", view.ID)
		}
		feed[i].Progress = int(view.Progress)
		feed[i].Hidden = view.Hidden.Bool
	}
	return feed, hasMore, nil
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
	video, err := l.DB.GetVideoByID(ctx, id, "channel")
	if err != nil && !database.IsErrNotFound(err) {
		return types.VideoProps{}, fmt.Errorf("get video: %w", err)
	}
	if video != nil && video.Channel != nil {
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

func (l *Library) Player(ctx context.Context, userID, videoID string) (types.VideoPlayerProps, error) {
	video, err := l.GetVideoByID(ctx, videoID)
	if err != nil {
		return types.VideoPlayerProps{}, err
	}
	player := types.VideoPlayerProps{Video: video, SkipSegments: []types.SegmentProps{}}
	settings := defaultSettings()
	if userID != "" {
		settings, err = GetUserSettings(ctx, l.DB, userID)
		if err != nil {
			return player, err
		}
		views, err := l.GetUserViews(ctx, userID, videoID)
		if err != nil && !database.IsErrNotFound(err) {
			return types.VideoPlayerProps{}, err
		}
		if view := views[videoID]; view != nil {
			player.Video.Hidden = view.Hidden.Bool
			player.Video.Progress = int(view.Progress)
		}
	}
	player.Volume = settings.PlayerVolume
	if video.IsPodcast() {
		if userID != "" && settings.PodcastSegments.Enabled {
			player.PodcastSegments = l.podcastPlayerSegments(ctx, videoID, settings.PodcastSegments.SelectedCategories)
		}
		return player, nil
	}
	if !settings.SponsorBlock.SponsorBlockEnabled || l.Sponsor == nil {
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
	player.AddSegments(segments...)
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

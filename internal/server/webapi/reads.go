package webapi

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/cufee/feedlr-yt/internal/api/rss"
	"github.com/cufee/feedlr-yt/internal/api/youtube"
	"github.com/cufee/feedlr-yt/internal/database"
	"github.com/cufee/feedlr-yt/internal/database/models"
	"github.com/cufee/feedlr-yt/internal/logic"
	"github.com/cufee/feedlr-yt/internal/types"
	"github.com/rs/zerolog/log"
	"go.laravel.com/web"
)

func (a *API) session(r *web.Request) (*web.Response, error) {
	data := Session{Capabilities: Capabilities{PodcastSearch: a.library.Podcasts.SearchAvailable(), YouTubeSync: a.sync != nil, TVSync: a.tv != nil}}
	if id := viewer(r); id != "" {
		u, err := a.db.GetUser(r, id)
		if err != nil {
			return nil, err
		}
		data.Authenticated = true
		data.UserID = id
		data.Username = u.Username
		if s := currentSession(r); s.Valid() {
			cookie, err := s.Refresh(r)
			if err != nil {
				return nil, err
			}
			return web.JSON(data).WithCookie(cookie), nil
		}
	}
	return web.JSON(data), nil
}

func source(r *web.Request, fallback types.MediaSource) (types.MediaSource, error) {
	s, ok := types.ParseMediaSource(cmp.Or(r.URL.Query().Get("source"), string(fallback)))
	if !ok {
		return s, invalid("source", "Choose all, youtube or podcasts")
	}
	return s, nil
}

func (a *API) enrich(ctx context.Context, props []types.VideoProps, userID string) ([]MediaItem, error) {
	items := mediaDTOs(props)
	if userID == "" || len(items) == 0 {
		return items, nil
	}
	pinned, err := a.library.GetWatchLaterVideoIDs(ctx, userID)
	if err != nil {
		return nil, err
	}
	subs, err := a.library.GetUserSubscribedChannels(ctx, userID)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]types.ChannelProps, len(subs))
	for _, sub := range subs {
		byID[sub.ID] = sub
	}
	for i := range items {
		items[i].InWatchLater = pinned[items[i].ID]
		if sub, ok := byID[items[i].Channel.ID]; ok {
			items[i].Channel = channelDTO(sub, true)
		}
		if items[i].Kind == "podcast" {
			items[i].Channel.IsPodcast = true
			items[i].Channel.Source = "podcasts"
		}
	}
	return items, nil
}

func (a *API) feed(r *web.Request) (*web.Response, error) {
	userID := viewer(r)
	p, err := logic.GetUserVideosProps(r, a.db, userID)
	if err != nil {
		return nil, err
	}
	// Fill the home grid with untouched items first, then watched items.
	// Trim only the combined tail so section boundaries never leave unused slots.
	const homeFeedLimit = 24
	p.New = p.New[:min(len(p.New), homeFeedLimit)]
	p.Watched = p.Watched[:min(len(p.Watched), homeFeedLimit-len(p.New))]
	watch, _, err := a.library.GetWatchLaterVideos(r, userID, 12, 0)
	if err != nil {
		return nil, err
	}
	items, err := a.enrich(r, slices.Concat(p.New, p.Watched, watch), userID)
	if err != nil {
		return nil, err
	}
	n, end := len(p.New), len(p.New)+len(p.Watched)
	return web.JSON(Feed{New: items[:n], Watched: items[n:end], WatchLater: items[end:], Onboarding: end == 0}), nil
}

func (a *API) history(r *web.Request) (*web.Response, error) {
	s, err := source(r, types.MediaSourceAll)
	if err != nil {
		return nil, err
	}
	limit, offset, err := pagination(r)
	if err != nil {
		return nil, err
	}
	userID := viewer(r)
	props, hasMore, err := a.library.GetRecentVideosProps(r, userID, s, limit, offset)
	if err != nil {
		return nil, err
	}
	items, err := a.enrich(r, props, userID)
	if err != nil {
		return nil, err
	}
	return web.JSON(MediaList{Items: items, Page: Page{Limit: limit, Offset: offset, HasMore: hasMore}}), nil
}

func (a *API) watchLater(r *web.Request) (*web.Response, error) {
	limit, offset, err := pagination(r)
	if err != nil {
		return nil, err
	}
	userID := viewer(r)
	p, more, err := a.library.GetWatchLaterVideos(r, userID, limit, offset)
	if err != nil {
		return nil, err
	}
	items, err := a.enrich(r, p, userID)
	if err != nil {
		return nil, err
	}
	return web.JSON(MediaList{Items: items, Page: Page{Limit: limit, Offset: offset, HasMore: more}}), nil
}

func (a *API) media(r *web.Request) (*web.Response, error) {
	id := r.PathValue("id")
	current, err := a.db.GetVideoByID(r, id)
	if err != nil {
		if !database.IsErrNotFound(err) || a.library.YouTube == nil || !youtubeID.MatchString(id) {
			return nil, err
		}
		if err = a.library.EnsureVideoCached(r, id); err != nil {
			return nil, fail(502, "media_unavailable", "This video could not be loaded")
		}
	} else {
		// Refresh before building the response so an ended stream's type and
		// duration are also available to the following playback request.
		a.refreshMediaMetadata(r.Context(), current)
		if err := r.Err(); err != nil {
			return nil, err
		}
	}
	userID := viewer(r)
	p, err := a.library.Player(r, userID, id)
	if err != nil {
		return nil, err
	}
	items, err := a.enrich(r, []types.VideoProps{p.Video}, userID)
	if err != nil {
		return nil, err
	}
	detail := MediaDetail{
		Item: items[0], Authenticated: userID != "", ReportProgress: userID != "", Volume: p.Volume,
		SkipSegments: p.SkipSegments, PodcastSegments: p.PodcastSegments, Playlists: []Playlist{}, MembershipIDs: []string{},
	}
	if detail.PodcastSegments.Status == "" {
		detail.PodcastSegments.Status = "idle"
	}
	if detail.PodcastSegments.Segments == nil {
		detail.PodcastSegments.Segments = []types.PodcastSegmentProps{}
	}
	if userID != "" {
		playlists, err := a.db.GetPlaylistSummaries(r, userID)
		if err != nil {
			return nil, err
		}
		detail.Playlists = playlistDTOs(playlists)
		membership, err := a.db.GetVideoPlaylistIDs(r, userID, id)
		if err != nil {
			return nil, err
		}
		detail.MembershipIDs = append(detail.MembershipIDs, membership...)
	}
	return web.JSON(detail), nil
}

func mediaMetadataStale(video *models.Video, now time.Time) bool {
	if video == nil || video.Type == string(youtube.VideoTypePodcastEpisode) || !youtubeID.MatchString(video.ID) {
		return false
	}
	threshold := 6 * time.Hour
	switch youtube.VideoType(video.Type) {
	case youtube.VideoTypeLiveStream, youtube.VideoTypeUpcomingStream, youtube.VideoTypeStreamRecording:
		threshold = time.Hour
	}
	return !video.UpdatedAt.Add(threshold).After(now)
}

func (a *API) refreshMediaMetadata(ctx context.Context, current *models.Video) {
	if !mediaMetadataStale(current, time.Now()) {
		return
	}
	fetch := a.fetchVideoMetadata
	if fetch == nil {
		if a.library.YouTube == nil {
			return
		}
		fetch = a.library.YouTube.GetVideoPlayerDetailsContext
	}
	// Viewers share the refresh, not the first viewer's connection or deadline.
	result := a.mediaRefresh.DoChan(current.ID, func() (any, error) {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		// Another request may have refreshed this row since it was first read.
		video, err := a.db.GetVideoByID(ctx, current.ID)
		if err != nil || !mediaMetadataStale(video, time.Now()) {
			return nil, err
		}
		select {
		case a.refreshSlots <- struct{}{}:
			defer func() { <-a.refreshSlots }()
		default:
			return nil, nil
		}
		details, err := fetch(ctx, video.ID)
		if err != nil {
			return nil, err
		}
		if details == nil || details.ID != video.ID || details.Type == "" {
			return nil, errors.New("video metadata is incomplete")
		}
		if details.Type == youtube.VideoTypeFailed {
			return nil, errors.New("video metadata is unavailable")
		}
		updated := *details
		updated.ChannelID = video.ChannelID
		if updated.PublishedAt.IsZero() || (updated.PublishedDateOnly && !video.PublishedAt.IsZero()) {
			updated.PublishedAt = video.PublishedAt
		}
		return nil, logic.UpdateVideoCache(ctx, a.db, &updated)
	})
	select {
	case <-ctx.Done():
		return
	case res := <-result:
		a.library.Metrics.ObserveVideoRefresh("refresh_video_cache", res.Err)
		if res.Err != nil {
			log.Warn().Err(res.Err).Str("videoID", current.ID).Msg("using cached video after metadata refresh failed")
		}
	}
}

func (a *API) subscriptions(r *web.Request) (*web.Response, error) {
	s, err := source(r, types.MediaSourceAll)
	if err != nil {
		return nil, err
	}
	props, err := a.library.GetUserSubscribedChannels(r, viewer(r))
	if err != nil {
		return nil, err
	}
	items := make([]Channel, 0, len(props))
	for _, p := range props {
		if s != types.MediaSourceAll && p.MediaSource() != s {
			continue
		}
		d := channelDTO(p, true)
		d.FeedURL = p.FeedURL
		items = append(items, d)
	}
	return web.JSON(map[string]any{"items": items}), nil
}

func (a *API) search(r *web.Request) (*web.Response, error) {
	s, err := source(r, types.MediaSourceYouTube)
	if err != nil {
		return nil, err
	}
	if s == types.MediaSourceAll {
		return nil, invalid("source", "Choose youtube or podcasts")
	}
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	maxLength := 100
	if s == types.MediaSourceYouTube {
		maxLength = 32
	}
	if len(q) < 3 || len(q) > maxLength {
		return nil, invalid("q", "Enter a search query between 3 and "+strconv.Itoa(maxLength)+" characters")
	}
	items := []Channel{}
	if s == types.MediaSourcePodcasts {
		results, err := a.library.SearchPodcasts(r, q, 12)
		if errors.Is(err, logic.ErrPodcastSearchUnavailable) {
			return nil, fail(503, "catalog_unavailable", "Podcast search is unavailable. Add an RSS feed URL instead.")
		}
		if err != nil {
			return nil, fail(502, "search_failed", "The podcast catalog could not be searched")
		}
		subscribed, err := a.library.GetUserSubscribedChannels(r, viewer(r))
		if err != nil {
			return nil, err
		}
		byID := map[string]types.ChannelProps{}
		byFeed := map[string]types.ChannelProps{}
		for _, sub := range subscribed {
			if !sub.IsPodcast {
				continue
			}
			byID[sub.ID] = sub
			byFeed[sub.FeedURL] = sub
		}
		for _, p := range results {
			d := Channel{ID: rss.ShowID(p.FeedURL), Title: p.Title, Description: p.Description, ArtworkURL: p.ArtworkURL, FeedURL: p.FeedURL, IsPodcast: true, Source: "podcasts", VideoFilter: "all"}
			if id, err := a.db.GetPodcastFeedAlias(r, p.FeedURL); err == nil {
				d.ID = id
			} else if !database.IsErrNotFound(err) {
				return nil, err
			}
			sub, ok := byID[d.ID]
			if !ok {
				sub, ok = byFeed[p.FeedURL]
			}
			if ok {
				d.ID = sub.ID
				d.Subscribed = true
				d.VideoFilter = cmp.Or(string(sub.VideoFilter), "all")
			}
			items = append(items, d)
		}
	} else {
		if a.library.YouTube == nil {
			return nil, fail(503, "youtube_unavailable", "YouTube search is unavailable")
		}
		results, err := a.library.SearchChannels(r, viewer(r), q, 12)
		if err != nil {
			return nil, fail(502, "search_failed", "YouTube could not be searched")
		}
		for _, p := range results {
			d := channelDTO(types.ChannelProps{Channel: p.Channel}, p.Subscribed)
			d.ArtworkURL = p.Thumbnail
			items = append(items, d)
		}
	}
	return web.JSON(map[string]any{"items": items}), nil
}

func (a *API) channel(r *web.Request) (*web.Response, error) {
	id := r.PathValue("id")
	userID := viewer(r)
	p, err := a.library.GetChannelPageProps(r, userID, id)
	if err != nil {
		return nil, err
	}
	d := channelDTO(p.Channel, p.Subscribed)
	d.FeedURL = p.Channel.FeedURL
	items, err := a.enrich(r, p.Videos, userID)
	if err != nil {
		return nil, err
	}
	return web.JSON(map[string]any{"channel": d, "items": items, "subscribed": p.Subscribed, "filter": p.VideoFilter}), nil
}

func (a *API) playlists(r *web.Request) (*web.Response, error) {
	p, err := a.db.GetPlaylistSummaries(r, viewer(r))
	if err != nil {
		return nil, err
	}
	return web.JSON(map[string]any{"items": playlistDTOs(p)}), nil
}

func (a *API) ownedPlaylist(next func(*web.Request, *models.Playlist) (*web.Response, error)) web.Handler {
	return handle(func(r *web.Request) (*web.Response, error) {
		p, err := a.db.PlaylistFromRoute(r)
		if err != nil {
			return nil, err
		}
		if p.UserID != viewer(r) {
			return nil, fail(404, "not_found", "This playlist is unavailable")
		}
		if p.System && r.Method != "GET" && r.Method != "HEAD" {
			return nil, fail(403, "system_playlist", "Use the dedicated Watch Later action for this playlist")
		}
		return next(r, p)
	})
}

func (a *API) playlist(r *web.Request, playlist *models.Playlist) (*web.Response, error) {
	p, err := a.library.GetPlaylistPageProps(r, playlist)
	if err != nil {
		return nil, err
	}
	d := playlistDTO(p.Playlist)
	d.System = playlist.System
	items, err := a.enrich(r, p.Videos, playlist.UserID)
	if err != nil {
		return nil, err
	}
	return web.JSON(map[string]any{"playlist": d, "items": items}), nil
}

package logic

import (
	"context"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/aarondl/null/v9"
	"github.com/cufee/feedlr-yt/internal/api/openrouter"
	"github.com/cufee/feedlr-yt/internal/api/podcastindex"
	"github.com/cufee/feedlr-yt/internal/api/rss"
	"github.com/cufee/feedlr-yt/internal/api/youtube"
	"github.com/cufee/feedlr-yt/internal/database"
	"github.com/cufee/feedlr-yt/internal/database/models"
	"github.com/cufee/feedlr-yt/internal/metrics"
	"github.com/cufee/feedlr-yt/internal/types"
	"github.com/pkg/errors"
	"golang.org/x/sync/singleflight"
)

// Podcasts owns the provider clients and coordinates work within one library.
type Podcasts struct {
	index                *podcastindex.Client
	ai                   *openrouter.Client
	recorder             *metrics.Recorder
	feeds                *rss.Client
	media                http.Client
	model                string
	transcriptionEnabled bool
	validations          singleflight.Group

	lifetime context.Context
	cancel   context.CancelFunc
	mu       sync.Mutex
	started  bool
	tasks    sync.WaitGroup
}

// NewPodcasts accepts nil providers. Feed subscriptions and previously cached
// analyses remain available without discovery or paid inference credentials.
func NewPodcasts(index *podcastindex.Client, ai *openrouter.Client, recorder *metrics.Recorder) *Podcasts {
	return NewPodcastsWithTransport(index, ai, recorder, nil)
}

// NewPodcastsWithTransport uses transport for RSS, audio and transcript requests.
func NewPodcastsWithTransport(index *podcastindex.Client, ai *openrouter.Client, recorder *metrics.Recorder, transport http.RoundTripper) *Podcasts {
	model := openrouter.ModelFromEnvironment()
	if ai != nil {
		model = ai.Model()
	}
	lifetime, cancel := context.WithCancel(context.Background())
	return &Podcasts{
		index:                index,
		ai:                   ai,
		recorder:             recorder,
		feeds:                rss.NewClient(transport),
		media:                http.Client{Transport: transport, Timeout: 5 * time.Minute},
		model:                model,
		transcriptionEnabled: strings.EqualFold(strings.TrimSpace(os.Getenv("PODCAST_TRANSCRIPTION_ENABLED")), "true"),
		lifetime:             lifetime,
		cancel:               cancel,
	}
}

// Close stops workers and shared source validations before the database closes.
func (p *Podcasts) Close() {
	// Serialize cancellation with task registration so nothing can start after Wait.
	p.mu.Lock()
	p.cancel()
	p.mu.Unlock()
	p.tasks.Wait()
}

var (
	// ErrPodcastSearchUnavailable is returned when no PodcastIndex API key is configured.
	ErrPodcastSearchUnavailable = errors.New("podcast search is not configured")
	// ErrInvalidFeedURL is returned when a feed URL cannot be parsed or has an unsupported scheme.
	ErrInvalidFeedURL = errors.New("invalid feed url")
)

// SearchPodcasts searches the PodcastIndex catalog.
func (l *Library) SearchPodcasts(
	ctx context.Context,
	query string,
	limit int,
) ([]types.PodcastSearchResultProps, error) {
	if l.Podcasts.index == nil {
		return nil, ErrPodcastSearchUnavailable
	}

	podcasts, err := l.Podcasts.index.SearchPodcasts(ctx, query, limit)
	if err != nil {
		return nil, errors.Wrap(err, "failed to search podcasts")
	}

	props := make([]types.PodcastSearchResultProps, 0, len(podcasts))
	for _, podcast := range podcasts {
		props = append(props, types.PodcastSearchResultProps{
			FeedURL:      podcast.FeedURL,
			Title:        podcast.Title,
			Description:  podcast.Description,
			ArtworkURL:   podcast.ArtworkURL,
			Author:       podcast.Author,
			EpisodeCount: podcast.EpisodeCount,
		})
	}
	return props, nil
}

// NewPodcastSubscription subscribes a user to a podcast feed. The feed is
// fetched immediately so the show and its recent episodes are cached before
// the subscription is created.
func (l *Library) NewPodcastSubscription(ctx context.Context, userID, feedURL string) (*types.ChannelProps, error) {
	channelID, result, err := l.Podcasts.fetchPodcastShow(ctx, feedURL)
	if err != nil {
		return nil, err
	}

	if sub, err := l.DB.FindSubscription(ctx, userID, channelID); err == nil && sub != nil {
		if err := l.rememberPodcastFeeds(ctx, channelID, feedURL, result.CanonicalURL); err != nil {
			return nil, err
		}
		return podcastChannelProps(channelID, result, true), nil
	} else if err != nil && !database.IsErrNotFound(err) {
		return nil, errors.Wrap(err, "failed to check subscription")
	}

	if err := l.persistPodcastShow(ctx, channelID, result.CanonicalURL, result, 50); err != nil {
		return nil, err
	}
	if err := l.rememberPodcastFeeds(ctx, channelID, feedURL, result.CanonicalURL); err != nil {
		return nil, err
	}
	if _, err := l.DB.NewSubscription(ctx, userID, channelID); err != nil {
		return nil, errors.Wrap(err, "failed to create subscription")
	}

	return podcastChannelProps(channelID, result, false), nil
}

// OpenPodcast caches a catalog result and returns its channel ID without
// subscribing the user.
func (l *Library) OpenPodcast(ctx context.Context, feedURL string) (string, error) {
	channelID, result, err := l.Podcasts.fetchPodcastShow(ctx, feedURL)
	if err != nil {
		return "", err
	}
	if err := l.persistPodcastShow(ctx, channelID, result.CanonicalURL, result, 50); err != nil {
		return "", err
	}
	if err := l.rememberPodcastFeeds(ctx, channelID, feedURL, result.CanonicalURL); err != nil {
		return "", err
	}
	return channelID, nil
}

func (l *Library) rememberPodcastFeeds(ctx context.Context, id string, urls ...string) error {
	if aliases, ok := l.DB.(database.PodcastFeedAliasesClient); ok {
		for _, feedURL := range urls {
			if err := aliases.SavePodcastFeedAlias(ctx, feedURL, id); err != nil {
				return err
			}
		}
	}
	return nil
}

func (p *Podcasts) fetchPodcastShow(ctx context.Context, feedURL string) (string, *rss.FetchResult, error) {
	parsed, err := parseFeedURL(feedURL)
	if err != nil {
		return "", nil, err
	}

	fctx, cancel := context.WithTimeout(ctx, time.Second*30)
	defer cancel()

	result, err := p.feeds.FetchFeed(fctx, parsed.String(), "", "")
	if err != nil {
		return "", nil, errors.Wrap(err, "failed to fetch feed")
	}
	if result.NotModified {
		return "", nil, errors.New("unexpected not modified response for initial feed request")
	}
	return rss.ShowID(result.CanonicalURL), result, nil
}

func parseFeedURL(feedURL string) (*url.URL, error) {
	parsed, err := url.Parse(feedURL)
	if err != nil {
		return nil, errors.Wrap(ErrInvalidFeedURL, feedURL)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" || parsed.Host == "" {
		return nil, errors.Wrap(ErrInvalidFeedURL, feedURL)
	}
	return parsed, nil
}

func podcastChannelProps(channelID string, result *rss.FetchResult, subscribed bool) *types.ChannelProps {
	return &types.ChannelProps{
		Channel: youtube.Channel{
			ID:          channelID,
			Title:       result.Show.Title,
			Thumbnail:   result.Show.ImageURL,
			Description: result.Show.Description,
		},
		FeedUpdatedAt: time.Now(),
		IsPodcast:     true,
		VideoFilter:   types.VideoFilterAll,
	}
}

func (l *Library) upsertPodcastShow(ctx context.Context, channelID, feedURL string, result *rss.FetchResult, limit int) error {
	cctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()

	// Episodes need a parent channel, but a partial import must keep the old
	// refresh time (zero for a new subscription) and HTTP validators.
	record, err := l.DB.GetChannel(cctx, channelID)
	if database.IsErrNotFound(err) {
		record = &models.Channel{ID: channelID}
	} else if err != nil {
		return errors.Wrap(err, "failed to get podcast channel")
	}
	record.Title = result.Show.Title
	record.Description = result.Show.Description
	record.Thumbnail = result.Show.ImageURL
	if err := l.DB.UpsertChannel(cctx, record); err != nil {
		return errors.Wrap(err, "failed to upsert channel")
	}
	if err := l.upsertEpisodes(ctx, channelID, feedURL, result.Episodes, limit); err != nil {
		return err
	}

	sctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()

	show := &models.PodcastShow{
		ChannelID:    channelID,
		FeedURL:      feedURL,
		Etag:         null.StringFrom(result.ETag),
		LastModified: null.StringFrom(result.LastModified),
	}
	if err := l.DB.UpsertPodcastShow(sctx, show); err != nil {
		return errors.Wrap(err, "failed to upsert podcast show")
	}
	return nil
}

func (l *Library) upsertEpisodes(ctx context.Context, channelID, feedURL string, episodes []rss.Episode, limit int) error {
	if len(episodes) > limit {
		episodes = episodes[:limit]
	}

	var updates []*models.Video
	for _, episode := range episodes {
		updates = append(updates, &models.Video{
			ID:          rss.EpisodeID(feedURL, episode.GUID),
			ChannelID:   channelID,
			Type:        string(youtube.VideoTypePodcastEpisode),
			Title:       types.NormalizeVideoTitle(episode.Title, youtube.VideoTypePodcastEpisode, episode.GUID),
			Description: episode.Description,
			Duration:    int64(episode.Duration),
			PublishedAt: episode.PublishedAt,
			Private:     false,
			MediaURL:    null.StringFrom(episode.MediaURL),
		})
	}
	if len(updates) == 0 {
		return nil
	}

	uctx, cancel := context.WithTimeout(ctx, time.Second*5)
	defer cancel()

	if err := l.DB.UpsertVideos(uctx, updates...); err != nil {
		return errors.Wrap(err, "failed to upsert episodes")
	}
	for _, episode := range episodes {
		if episode.Transcript == nil {
			if err := l.DB.DeletePodcastTranscript(uctx, rss.EpisodeID(feedURL, episode.GUID)); err != nil {
				return errors.Wrap(err, "failed to remove episode transcript metadata")
			}
			continue
		}
		if err := l.DB.UpsertPodcastTranscript(uctx, database.PodcastTranscript{
			VideoID: rss.EpisodeID(feedURL, episode.GUID), URL: episode.Transcript.URL,
			MIMEType: episode.Transcript.MIMEType, Language: episode.Transcript.Language, Rel: episode.Transcript.Rel,
		}); err != nil {
			return errors.Wrap(err, "failed to upsert episode transcript")
		}
	}
	return nil
}

// CachePodcastEpisodes refreshes the given podcast channels from their RSS
// feeds using conditional GET requests. A 304 response still bumps the
// channel's feed refresh timestamp.
func (l *Library) CachePodcastEpisodes(ctx context.Context, limit int, channelIDs ...string) error {
	var lastErr error
	for _, channelID := range channelIDs {
		if err := l.cachePodcastShow(ctx, limit, channelID); err != nil {
			lastErr = err
		}
	}
	l.Metrics.ObserveVideoRefresh("cache_podcast_episodes", lastErr)
	return lastErr
}

func (l *Library) cachePodcastShow(ctx context.Context, limit int, channelID string) error {
	sctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()

	show, err := l.DB.GetPodcastShow(sctx, channelID)
	if database.IsErrNotFound(err) {
		return nil // not a podcast channel
	}
	if err != nil {
		return errors.Wrap(err, "db#GetPodcastShow")
	}

	fctx, cancel := context.WithTimeout(ctx, time.Second*30)
	defer cancel()

	result, err := l.Podcasts.feeds.FetchFeed(fctx, show.FeedURL, show.Etag.String, show.LastModified.String)
	if err != nil {
		return errors.Wrap(err, "rss#FetchFeed")
	}
	return l.persistPodcastShow(ctx, channelID, show.FeedURL, result, limit)
}

func (l *Library) persistPodcastShow(ctx context.Context, channelID, feedURL string, result *rss.FetchResult, limit int) error {
	if !result.NotModified {
		if err := l.upsertPodcastShow(ctx, channelID, feedURL, result, limit); err != nil {
			return err
		}
	}

	tctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()

	if err := l.DB.SetChannelFeedUpdatedAt(tctx, channelID, time.Now()); err != nil {
		return errors.Wrap(err, "db#SetChannelFeedUpdatedAt")
	}
	return nil
}

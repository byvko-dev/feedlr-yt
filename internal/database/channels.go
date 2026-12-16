package database

import (
	"context"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/cufee/feedlr-yt/internal/database/models"
	"go.laravel.com/db"
)

type ChannelsClient interface {
	GetChannel(ctx context.Context, channelId string, opts ...ChannelQuery) (*models.Channel, error)
	GetChannels(ctx context.Context, opts ...ChannelQuery) ([]*models.Channel, error)
	GetChannelsForUpdate(ctx context.Context) ([]string, error)
	UpsertChannel(ctx context.Context, data *models.Channel) error
	SetChannelFeedUpdatedAt(ctx context.Context, channelID string, updatedAt time.Time) error
}

type ChannelQuery func(*channelQuery)

type channelQuery struct {
	id                []string
	withVideos        bool
	videosLimit       int
	withSubscriptions bool
	withPodcastShow   bool
}

type channelQuerySlice []ChannelQuery

func (s channelQuerySlice) opts() channelQuery {
	var o channelQuery
	for _, apply := range s {
		apply(&o)
	}
	return o
}

var Channel channel

type channel struct{}

func (channel) WithVideos(limit int) ChannelQuery {
	return func(o *channelQuery) {
		o.videosLimit = limit
		o.withVideos = true
	}
}
func (channel) WithSubscriptions() ChannelQuery {
	return func(o *channelQuery) {
		o.withSubscriptions = true
	}
}
func (channel) ID(ids ...string) ChannelQuery {
	return func(o *channelQuery) {
		o.id = append(o.id, ids...)
	}
}
func (channel) WithPodcastShow() ChannelQuery {
	return func(o *channelQuery) {
		o.withPodcastShow = true
	}
}

// Laravel scans rows into values. Keep one address per row for the client API
// and for relationships that point back to the same objects.
func getPointers[T any](ctx context.Context, query *db.Query) ([]*T, error) {
	rows, err := query.Get[T](ctx)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	result := make([]*T, len(rows))
	for i := range rows {
		result[i] = &rows[i]
	}
	return result, nil
}

func (c *postgresClient) GetChannels(ctx context.Context, o ...ChannelQuery) ([]*models.Channel, error) {
	opts := channelQuerySlice(o).opts()
	query := db.Table("channels")
	if opts.id != nil {
		query = query.WhereIn("id", opts.id)
	}
	channels, err := getPointers[models.Channel](c.context(ctx), query)
	if err != nil {
		return nil, err
	}
	if err := c.loadChannelRelations(ctx, channels, opts); err != nil {
		return nil, err
	}
	return channels, nil
}

func (c *postgresClient) GetChannel(ctx context.Context, channelId string, o ...ChannelQuery) (*models.Channel, error) {
	ch, err := oneRecord(db.Table("channels").Find[models.Channel](c.context(ctx), channelId))
	if err != nil {
		return nil, err
	}
	if err := c.loadChannelRelations(ctx, []*models.Channel{ch}, channelQuerySlice(o).opts()); err != nil {
		return nil, err
	}
	return ch, nil
}

func (c *postgresClient) loadChannelRelations(ctx context.Context, channels []*models.Channel, opts channelQuery) error {
	if len(channels) == 0 || !(opts.withVideos || opts.withSubscriptions || opts.withPodcastShow) {
		return nil
	}
	ids := make([]string, len(channels))
	byID := make(map[string]*models.Channel, len(channels))
	for i, ch := range channels {
		ids[i] = ch.ID
		byID[ch.ID] = ch
		ch.R = &models.ChannelRelations{}
	}
	if opts.withVideos {
		// The limit applies across the entire result, not per channel.
		videos, err := c.FindVideos(ctx, Video.Channel(ids...), Video.TypeNot("private", "short"), Video.Limit(opts.videosLimit))
		if err != nil {
			return err
		}
		for _, v := range videos {
			ch := byID[v.ChannelID]
			ch.R.Videos = append(ch.R.Videos, v)
			v.R = &models.VideoRelations{Channel: ch}
		}
	}
	if opts.withSubscriptions {
		subs, err := db.Table("subscriptions").WhereIn("channel_id", ids).Get[models.Subscription](c.context(ctx))
		if err != nil {
			return err
		}
		for i := range subs {
			sub := &subs[i]
			ch := byID[sub.ChannelID]
			ch.R.Subscriptions = append(ch.R.Subscriptions, sub)
			sub.R = &models.SubscriptionRelations{Channel: ch}
		}
	}
	if opts.withPodcastShow {
		shows, err := db.Table("podcast_shows").WhereIn("channel_id", ids).Get[models.PodcastShow](c.context(ctx))
		if err != nil {
			return err
		}
		for i := range shows {
			show := &shows[i]
			ch := byID[show.ChannelID]
			ch.R.PodcastShow = show
			show.R = &models.PodcastShowRelations{Channel: ch}
		}
	}
	return nil
}

// Load each distinct channel once for a batch of videos or subscriptions.
func (c *postgresClient) loadRelatedChannels(ctx context.Context, byID map[string]*models.Channel, withPodcastShow bool) error {
	if len(byID) == 0 {
		return nil
	}
	opts := []ChannelQuery{Channel.ID(slices.Collect(maps.Keys(byID))...)}
	if withPodcastShow {
		opts = append(opts, Channel.WithPodcastShow())
	}
	channels, err := c.GetChannels(ctx, opts...)
	if err != nil {
		return err
	}
	for _, ch := range channels {
		if ch.R == nil {
			ch.R = &models.ChannelRelations{}
		}
		byID[ch.ID] = ch
	}
	return nil
}

func (c *postgresClient) GetChannelsForUpdate(ctx context.Context) ([]string, error) {
	ctx = c.context(ctx)
	// Podcast channels are refreshed on their own schedule from their RSS feeds.
	channelIDs, err := db.Table("subscriptions").Distinct().
		WhereNotIn("channel_id", db.Table("podcast_shows").Select("channel_id")).
		Pluck[string](ctx, "channel_id")
	if err != nil || len(channelIDs) == 0 {
		return nil, err
	}

	videos, err := db.Table("videos").Select("channel_id", "published_at").
		WhereIn("channel_id", channelIDs).OrderByDesc("published_at").
		Limit(5).LimitPer("channel_id").Get[models.Video](ctx)
	if err != nil {
		return nil, err
	}

	channelUploads := make(map[string][]time.Time)
	for _, r := range videos {
		channelUploads[r.ChannelID] = append(channelUploads[r.ChannelID], r.PublishedAt)
	}

	var toUpdate []string
	for _, id := range channelIDs {
		uploads := channelUploads[id]
		if len(uploads) < 3 {
			toUpdate = append(toUpdate, id)
			continue
		}

		// Calculate the average frequency of uploads
		var total float64
		for i := 0; i < len(uploads)-1; i++ {
			total += uploads[i].Sub(uploads[i+1]).Seconds()
		}
		averageFreq := total / float64(len(uploads)-1)

		// Determine if the channel should be updated
		if time.Since(uploads[0]).Seconds() < (averageFreq * 0.5) {
			continue
		}
		toUpdate = append(toUpdate, id)
	}
	return toUpdate, nil
}

func (c *postgresClient) UpsertChannel(ctx context.Context, data *models.Channel) error {
	if data == nil {
		return errors.New("no channel provided for upsert")
	}
	data.ID = ensureID(data.ID)
	data.UpdatedAt = time.Now().UTC()
	if data.CreatedAt.IsZero() {
		data.CreatedAt = data.UpdatedAt
	}
	_, err := db.Table("channels").Upsert(c.context(ctx), []db.Values{{
		"id": data.ID, "created_at": data.CreatedAt, "updated_at": data.UpdatedAt,
		"title": data.Title, "description": data.Description, "thumbnail": data.Thumbnail,
		"feed_updated_at": data.FeedUpdatedAt, "uploads_playlist_id": data.UploadsPlaylistID,
	}}, []string{"id"}, nil)
	return err
}

func (c *postgresClient) SetChannelFeedUpdatedAt(ctx context.Context, channelID string, updatedAt time.Time) error {
	_, err := db.Table("channels").WhereEq("id", channelID).Update(c.context(ctx), db.Values{"feed_updated_at": updatedAt})
	return err
}

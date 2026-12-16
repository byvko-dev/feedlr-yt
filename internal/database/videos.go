package database

import (
	"context"
	"database/sql"
	"time"

	"github.com/aarondl/null/v9"
	"github.com/cufee/feedlr-yt/internal/database/models"
	"github.com/pkg/errors"
	"go.laravel.com/db"
)

type VideosClient interface {
	GetVideoByID(ctx context.Context, id string, o ...VideoQuery) (*models.Video, error)
	FindVideos(ctx context.Context, o ...VideoQuery) ([]*models.Video, error)
	UpsertVideos(ctx context.Context, videos ...*models.Video) error
	TouchVideoUpdatedAt(ctx context.Context, id string) error
}

type VideoQuery func(o *videoQuery)

type videoQuery struct {
	withChannel bool
	limit       int
	id          []string
	channels    []string
	typesIn     []string
	typesNotIn  []string
	columns     []string
}

type videoQuerySlice []VideoQuery

func (s videoQuerySlice) opts() videoQuery {
	var q videoQuery
	for _, apply := range s {
		apply(&q)
	}
	return q
}

var Video video

type video struct{}

func (video) WithChannel() VideoQuery {
	return func(o *videoQuery) {
		o.withChannel = true
	}
}
func (video) Channel(id ...string) VideoQuery {
	return func(o *videoQuery) {
		o.channels = append(o.channels, id...)
	}
}
func (video) TypeEq(types ...string) VideoQuery {
	return func(o *videoQuery) {
		o.typesIn = append(o.typesIn, types...)
	}
}
func (video) TypeNot(types ...string) VideoQuery {
	return func(o *videoQuery) {
		o.typesNotIn = append(o.typesNotIn, types...)
	}
}
func (video) ID(id ...string) VideoQuery {
	return func(o *videoQuery) {
		o.id = append(o.id, id...)
	}
}
func (video) Limit(limit int) VideoQuery {
	return func(o *videoQuery) {
		o.limit = limit
	}
}
func (video) Select(columns ...string) VideoQuery {
	return func(o *videoQuery) {
		o.columns = append(o.columns, columns...)
	}
}

func (c *postgresClient) GetVideoByID(ctx context.Context, id string, o ...VideoQuery) (*models.Video, error) {
	opts := videoQuerySlice(o).opts()
	v, err := oneRecord(db.Table("videos").Find[models.Video](c.context(ctx), id))
	if err != nil {
		return nil, err
	}
	if opts.withChannel {
		if err := c.loadVideoChannels(ctx, []*models.Video{v}); err != nil {
			return nil, err
		}
	}
	return v, nil
}

func (c *postgresClient) FindVideos(ctx context.Context, o ...VideoQuery) ([]*models.Video, error) {
	opts := videoQuerySlice(o).opts()
	query := db.Table("videos").Select(opts.columns...).
		OrderByDesc("published_at").OrderByDesc("created_at").OrderByDesc("id")
	if opts.limit > 0 {
		query = query.Limit(opts.limit)
	}
	if opts.channels != nil {
		query = query.WhereIn("channel_id", opts.channels)
	}
	if opts.typesIn != nil {
		query = query.WhereIn("type", opts.typesIn)
	}
	if opts.typesNotIn != nil {
		query = query.WhereNotIn("type", opts.typesNotIn)
	}
	if opts.id != nil {
		query = query.WhereIn("id", opts.id)
	}
	videos, err := getPointers[models.Video](c.context(ctx), query)
	if err != nil {
		return nil, err
	}
	if opts.withChannel {
		if err := c.loadVideoChannels(ctx, videos); err != nil {
			return nil, err
		}
	}
	return videos, nil
}

func (c *postgresClient) loadVideoChannels(ctx context.Context, videos []*models.Video) error {
	channels := make(map[string]*models.Channel)
	for _, v := range videos {
		channels[v.ChannelID] = nil
	}
	if err := c.loadRelatedChannels(ctx, channels, false); err != nil {
		return errors.Wrap(err, "failed to load video channel")
	}
	for _, v := range videos {
		ch := channels[v.ChannelID]
		v.R = &models.VideoRelations{Channel: ch}
		if ch != nil {
			ch.R.Videos = append(ch.R.Videos, v)
		}
	}
	return nil
}

func (c *postgresClient) UpsertVideos(ctx context.Context, videos ...*models.Video) error {
	ctx = c.context(ctx)
	for _, v := range videos {
		if v == nil {
			return errors.New("no video provided for upsert")
		}
		v.ID = ensureID(v.ID)
		v.UpdatedAt = time.Now().UTC()
		if v.CreatedAt.IsZero() {
			v.CreatedAt = v.UpdatedAt
		}
		// A refresh must keep the original creation time, including on the caller's model.
		err := db.SelectOneInto(ctx, v, `
			INSERT INTO videos (id, created_at, updated_at, title, description, duration, published_at, private, type, media_url, channel_id)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (id) DO UPDATE SET
				updated_at = excluded.updated_at, title = excluded.title, description = excluded.description,
				duration = excluded.duration, published_at = excluded.published_at, private = excluded.private,
				type = excluded.type, media_url = excluded.media_url, channel_id = excluded.channel_id
			RETURNING created_at`, v.ID, v.CreatedAt, v.UpdatedAt, v.Title, v.Description, v.Duration,
			v.PublishedAt, v.Private, v.Type, v.MediaURL, v.ChannelID)
		if err != nil {
			return err
		}
	}
	return nil
}

func (c *postgresClient) TouchVideoUpdatedAt(ctx context.Context, id string) error {
	updated, err := db.Table("videos").WhereEq("id", id).Update(c.context(ctx), db.Values{"updated_at": time.Now().UTC()})
	if err == nil && updated == 0 {
		return sql.ErrNoRows
	}
	return err
}

type ViewsClient interface {
	GetUserViews(ctx context.Context, userID string, videoID ...string) ([]*models.View, error)
	GetRecentUserViews(ctx context.Context, userID string, limit int) ([]*models.View, error)
	GetRecentUserViewsForVideoType(ctx context.Context, userID, videoType string, exclude bool, limit int) ([]*models.View, error)
	UpsertView(ctx context.Context, view *models.View) error
}

func userViewsQuery(userID string, limit int) *db.Query {
	query := db.Table("views").Select("views.*").WhereEq("views.user_id", userID).
		OrderByDesc("views.updated_at").OrderByDesc("views.id")
	if limit > 0 {
		query = query.Limit(limit)
	}
	return query
}

func (c *postgresClient) GetUserViews(ctx context.Context, userID string, videoID ...string) ([]*models.View, error) {
	query := userViewsQuery(userID, 0)
	if videoID != nil {
		query = query.WhereIn("video_id", videoID)
	}
	return getPointers[models.View](c.context(ctx), query)
}

func (c *postgresClient) GetRecentUserViews(ctx context.Context, userID string, limit int) ([]*models.View, error) {
	return getPointers[models.View](c.context(ctx), userViewsQuery(userID, limit))
}

// GetRecentUserViewsForVideoType filters views through their videos before
// applying the limit, so each source-specific recent feed is complete.
func (c *postgresClient) GetRecentUserViewsForVideoType(ctx context.Context, userID, videoType string, exclude bool, limit int) ([]*models.View, error) {
	query := userViewsQuery(userID, limit).Join("videos", "views.video_id", "=", "videos.id")
	if exclude {
		query = query.WhereNe("videos.type", videoType)
	} else {
		query = query.WhereEq("videos.type", videoType)
	}
	return getPointers[models.View](c.context(ctx), query)
}

// UpsertView is one statement, so concurrent first views of a video from
// different replicas update the same row instead of failing on its unique index.
func (c *postgresClient) UpsertView(ctx context.Context, view *models.View) error {
	if view == nil {
		return errors.New("no view provided for upsert")
	}
	view.ID = ensureID(view.ID)
	view.UpdatedAt = time.Now().UTC()
	if view.CreatedAt.IsZero() {
		view.CreatedAt = view.UpdatedAt
	}
	// An omitted hidden flag defaults to false; an explicit NULL stays NULL.
	hidden := view.Hidden
	if hidden == (null.Bool{}) {
		hidden = null.BoolFrom(false)
	}
	err := db.SelectOneInto(c.context(ctx), view, `
		INSERT INTO views (id, created_at, updated_at, user_id, video_id, progress, hidden)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (video_id, user_id) DO UPDATE SET
			progress = excluded.progress, updated_at = excluded.updated_at, hidden = excluded.hidden
		RETURNING id, created_at`, view.ID, view.CreatedAt, view.UpdatedAt, view.UserID,
		view.VideoID, view.Progress, hidden)
	if err == nil {
		view.Hidden = hidden
	}
	return err
}

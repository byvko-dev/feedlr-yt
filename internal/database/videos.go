package database

import (
	"context"
	"errors"
	"time"

	"github.com/aarondl/null/v9"
	"github.com/cufee/feedlr-yt/internal/database/models"
	"go.laravel.com/db"
	"go.laravel.com/model"
)

type VideosClient interface {
	GetVideoByID(ctx context.Context, id string, relations ...string) (*models.Video, error)
	GetChannelVideos(ctx context.Context, channelIDs []string, filter string, limit int) ([]*models.Video, error)
	GetCachedVideoIDs(ctx context.Context, channelID string, limit int) ([]string, error)
	GetVideoRecheckIDs(ctx context.Context, channelID string, limit int) ([]string, error)
	UpsertVideos(ctx context.Context, videos ...*models.Video) error
}

func (c *postgresClient) GetVideoByID(ctx context.Context, id string, relations ...string) (*models.Video, error) {
	return oneRecord(model.Query[models.Video]().With(relations...).Find(c.context(ctx), id))
}

func newestVideos() *model.Builder[models.Video] {
	return model.Query[models.Video]().OrderByDesc("published_at").OrderByDesc("created_at").OrderByDesc("id")
}

func (c *postgresClient) GetChannelVideos(ctx context.Context, channelIDs []string, filter string, limit int) ([]*models.Video, error) {
	if len(channelIDs) == 0 {
		return nil, nil
	}
	query := newestVideos().WhereIn("channel_id", channelIDs).With("channel")
	switch filter {
	case "videos":
		query = query.WhereEq("type", "video")
	case "streams":
		query = query.WhereIn("type", []string{"live_stream", "upcoming_stream", "stream_recording"})
	default:
		query = query.WhereNotIn("type", []string{"private", "short", "failed"})
	}
	if limit > 0 {
		query = query.Limit(limit)
	}
	return pointers(query.Get(c.context(ctx)))
}

func (c *postgresClient) GetCachedVideoIDs(ctx context.Context, channelID string, limit int) ([]string, error) {
	return newestVideos().WhereEq("channel_id", channelID).WhereNe("type", "failed").
		WhereRaw("(published_at <> ? OR type = 'short')", time.Time{}).
		Limit(limit).Pluck[string](c.context(ctx), "id")
}

func (c *postgresClient) GetVideoRecheckIDs(ctx context.Context, channelID string, limit int) ([]string, error) {
	return newestVideos().WhereEq("channel_id", channelID).
		WhereRaw("(type = 'failed' OR (published_at = ? AND type NOT IN ('private', 'short', 'podcast_episode')))", time.Time{}).
		Limit(limit).Pluck[string](c.context(ctx), "id")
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
		// TV and channel imports can supply complementary metadata on different replicas.
		err := db.SelectOneInto(ctx, v, `
			INSERT INTO videos (id, created_at, updated_at, title, description, duration, published_at, private, type, media_url, channel_id)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (id) DO UPDATE SET
				updated_at = excluded.updated_at, title = excluded.title, description = excluded.description,
				duration = CASE WHEN excluded.type <> 'podcast_episode' AND excluded.duration = 0
					THEN videos.duration ELSE excluded.duration END,
				published_at = CASE WHEN excluded.type <> 'podcast_episode' AND excluded.published_at = ?
					THEN videos.published_at ELSE excluded.published_at END,
				type = CASE WHEN videos.type = 'short' AND excluded.type = 'video' THEN 'short' ELSE excluded.type END,
				private = excluded.private, media_url = excluded.media_url, channel_id = excluded.channel_id
			WHERE excluded.type <> 'failed' OR videos.type = 'failed'
			RETURNING created_at, duration, published_at, type`, v.ID, v.CreatedAt, v.UpdatedAt, v.Title, v.Description,
			v.Duration, v.PublishedAt, v.Private, v.Type, v.MediaURL, v.ChannelID, time.Time{})
		if v.Type == "failed" && IsErrNotFound(err) {
			// The playlist can date an existing TV entry even when the player refuses it.
			if v.PublishedAt.IsZero() {
				continue
			}
			_, err = db.Exec(ctx, `UPDATE videos SET published_at = ?
				WHERE id = ? AND channel_id = ? AND published_at = ? AND type NOT IN ('private', 'podcast_episode')`,
				v.PublishedAt, v.ID, v.ChannelID, time.Time{})
		}
		if err != nil {
			return err
		}
	}
	return nil
}

type ViewsClient interface {
	GetUserViews(ctx context.Context, userID string, videoID ...string) ([]*models.View, error)
	GetRecentUserViews(ctx context.Context, userID, source string, limit, offset int) ([]*models.View, error)
	UpsertView(ctx context.Context, view *models.View) error
}

// A single snapshot prevents a gap or duplicate when another replica promotes a TV view.
const viewerHistory = `SELECT * FROM (
	SELECT id, created_at, updated_at, user_id, video_id, progress, hidden FROM views
	UNION ALL
	SELECT '', observed_at, observed_at, user_id, video_id, progress, false FROM pending_tv_progress p
	WHERE NOT EXISTS (SELECT 1 FROM views v WHERE v.user_id = p.user_id AND v.video_id = p.video_id)
) history WHERE user_id = ?`

func (c *postgresClient) GetUserViews(ctx context.Context, userID string, videoID ...string) ([]*models.View, error) {
	if videoID == nil {
		return pointers(model.Query[models.View]().WhereEq("user_id", userID).OrderByDesc("updated_at").OrderByDesc("id").Get(c.context(ctx)))
	}
	var views []models.View
	err := db.SelectInto(c.context(ctx), &views, viewerHistory+` AND video_id = ANY(?) ORDER BY updated_at DESC, id DESC`, userID, videoID)
	return pointers(views, err)
}

func (c *postgresClient) GetRecentUserViews(ctx context.Context, userID, source string, limit, offset int) ([]*models.View, error) {
	query := viewerHistory
	switch source {
	case "podcasts":
		query += ` AND EXISTS (SELECT 1 FROM videos WHERE id = history.video_id AND type = 'podcast_episode')`
	case "youtube":
		query += ` AND NOT EXISTS (SELECT 1 FROM videos WHERE id = history.video_id AND type = 'podcast_episode')`
	}
	ctx = c.context(ctx)
	var views []models.View
	if err := db.SelectInto(ctx, &views, query+` ORDER BY updated_at DESC, id DESC, video_id DESC LIMIT ? OFFSET ?`, userID, limit, offset); err != nil {
		return nil, err
	}
	return pointers(views, model.LoadMany(ctx, views, "video.channel"))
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

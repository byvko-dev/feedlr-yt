package database

import (
	"context"
	"database/sql"
	"time"

	"github.com/aarondl/null/v9"
	"github.com/cufee/feedlr-yt/internal/database/models"
	"github.com/pkg/errors"
	"go.laravel.com/db"
	"go.laravel.com/model"
)

type PlaylistsClient interface {
	GetPlaylistBySlug(ctx context.Context, userID, slug string) (*models.Playlist, error)
	PlaylistFromRoute(r model.Request) (*models.Playlist, error)
	GetUserPlaylists(ctx context.Context, userID string) ([]*models.Playlist, error)
	GetPlaylistSummaries(ctx context.Context, userID string) ([]models.PlaylistSummary, error)
	GetPlaylistExportVideoIDs(ctx context.Context, playlist *models.Playlist) ([]string, error)
	GetVideoPlaylistIDs(ctx context.Context, userID, videoID string) ([]string, error)
	CreatePlaylist(ctx context.Context, playlist *models.Playlist) error
	UpdatePlaylist(ctx context.Context, playlist *models.Playlist) error
	DeletePlaylist(ctx context.Context, playlistID string) error
	AppendImportedPlaylistItems(ctx context.Context, playlist *models.Playlist, videoIDs []string, complete bool) (int, error)
	GetPlaylistItems(ctx context.Context, playlistID string) ([]models.PlaylistItem, error)
	GetWatchLaterItems(ctx context.Context, playlistID string, limit, offset int) ([]models.PlaylistItem, error)
	GetPlaylistVideoIDs(ctx context.Context, playlistID string) ([]string, error)
	SwapPlaylistItemPositions(ctx context.Context, playlistID, videoID, direction string) error
	CleanupExpiredPlaylistItems(ctx context.Context) (int64, error)
}

func (c *postgresClient) GetPlaylistBySlug(ctx context.Context, userID, slug string) (*models.Playlist, error) {
	return oneRecord(model.Query[models.Playlist]().WhereEq("user_id", userID).WhereEq("slug", slug).First(c.context(ctx)))
}

func (c *postgresClient) PlaylistFromRoute(r model.Request) (*models.Playlist, error) {
	return oneRecord(model.Query[models.Playlist]().On(c.conn).FromRoute(r, "id"))
}

func userPlaylists(userID string) *model.Builder[models.Playlist] {
	return model.Query[models.Playlist]().WhereEq("user_id", userID).WhereEq("system", false)
}

func byPosition(items *model.Builder[models.PlaylistItem]) *model.Builder[models.PlaylistItem] {
	return items.OrderBy("position").OrderBy("id")
}

func (c *postgresClient) GetUserPlaylists(ctx context.Context, userID string) ([]*models.Playlist, error) {
	return pointers(userPlaylists(userID).OrderByDesc("updated_at").Get(c.context(ctx)))
}

func (c *postgresClient) GetPlaylistSummaries(ctx context.Context, userID string) ([]models.PlaylistSummary, error) {
	ctx = c.context(ctx)
	// Aggregate in PostgreSQL so the number of video IDs never determines the bind count.
	summaries := db.Table("playlists").WhereEq("playlists.user_id", userID).WhereEq("playlists.system", false).
		LeftJoin("playlist_items", "playlist_items.playlist_id", "=", "playlists.id").
		Select("playlists.id", "playlists.name", "playlists.description", "playlists.slug", "playlists.updated_at").
		SelectRaw(`coalesce(playlists.youtube_playlist_id, '') as youtube_playlist_id,
			count(playlist_items.id) as video_count,
			coalesce((array_agg(playlist_items.video_id order by playlist_items.position, playlist_items.id))[1], '') as thumbnail_video_id`).
		GroupBy("playlists.id").OrderByDesc("playlists.updated_at")
	rows, err := summaries.LeftJoin("videos", "videos.id", "=", "playlist_items.video_id").
		LeftJoinOn("views", func(q *db.Query) *db.Query {
			return q.WhereColumn("views.video_id", "=", "videos.id").WhereEq("views.user_id", userID)
		}).SelectRaw(`coalesce(div(100 * sum(greatest(0, least(coalesce(views.progress, 0), videos.duration))),
			nullif(sum(greatest(0, videos.duration)), 0)), 0) as progress`).Get[models.PlaylistSummary](ctx)
	if err != nil && ctx.Err() == nil {
		// Preserve counts and thumbnails when progress is unavailable.
		return summaries.Get[models.PlaylistSummary](ctx)
	}
	return rows, err
}

func (c *postgresClient) GetPlaylistExportVideoIDs(ctx context.Context, playlist *models.Playlist) ([]string, error) {
	query := db.Table("playlists").WhereEq("playlists.id", playlist.ID).WhereEq("playlists.user_id", playlist.UserID).
		LeftJoin("playlist_items", "playlist_items.playlist_id", "=", "playlists.id").
		LeftJoinOn("videos", func(q *db.Query) *db.Query {
			return q.WhereColumn("videos.id", "=", "playlist_items.video_id").WhereEq("videos.private", false).WhereNe("videos.type", "podcast_episode")
		})
	if playlist.System && playlist.Slug == "watch-later" {
		query = query.OrderByDesc("playlist_items.created_at").OrderByDesc("playlist_items.id")
	} else {
		query = query.OrderBy("playlist_items.position").OrderBy("playlist_items.id")
	}
	// Empty playlists yield a null ID; deleted playlists must not trigger remote writes.
	rows, err := query.Pluck[sql.NullString](c.context(ctx), "videos.id")
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, sql.ErrNoRows
	}
	var ids []string
	for _, row := range rows {
		if row.String != "" {
			ids = append(ids, row.String)
		}
	}
	return ids, nil
}

func (c *postgresClient) GetVideoPlaylistIDs(ctx context.Context, userID, videoID string) ([]string, error) {
	return userPlaylists(userID).WhereRelationEq("items", "video_id", videoID).OrderBy("id").Pluck[string](c.context(ctx), "id")
}

func (c *postgresClient) CreatePlaylist(ctx context.Context, playlist *models.Playlist) error {
	if playlist == nil {
		return errors.New("no playlist provided for insertion")
	}
	playlist.ID = ensureID(playlist.ID)
	return model.Create(c.context(ctx), playlist)
}

func (c *postgresClient) UpdatePlaylist(ctx context.Context, playlist *models.Playlist) error {
	return model.Query[models.Playlist]().WhereEq("id", playlist.ID).Select("updated_at").
		UpdateReturningInto(c.context(ctx), playlist, db.Values{
			"name": playlist.Name, "description": playlist.Description,
			"youtube_playlist_id": playlist.YoutubePlaylistID, "updated_at": time.Now().UTC(),
		})
}

func (c *postgresClient) DeletePlaylist(ctx context.Context, playlistID string) error {
	return model.Delete(c.context(ctx), &models.Playlist{ID: playlistID})
}

func lockPlaylist(ctx context.Context, conn *stateConn, playlistID string) error {
	_, err := conn.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", "playlist:"+playlistID)
	return err
}

// AppendImportedPlaylistItems takes distinct IDs in remote order. Filter out
// concurrent additions before numbering rows, and keep partial imports retryable.
func (c *postgresClient) AppendImportedPlaylistItems(ctx context.Context, playlist *models.Playlist, videoIDs []string, complete bool) (int, error) {
	playlistID := playlist.ID
	itemIDs := make([]string, len(videoIDs))
	for i := range itemIDs {
		itemIDs[i] = ensureID("")
	}
	var added int64
	err := c.immediate(ctx, "playlist:"+playlistID, func(conn *stateConn) error {
		if len(videoIDs) > 0 {
			result, err := conn.ExecContext(ctx, `INSERT INTO playlist_items (id, created_at, updated_at, playlist_id, video_id, position)
				SELECT incoming.id, now(), now(), $1, incoming.video_id,
					(SELECT COALESCE(MAX(position), -1) FROM playlist_items WHERE playlist_id = $1)
					+ row_number() OVER (ORDER BY incoming.ord)
				FROM unnest($2::text[], $3::text[]) WITH ORDINALITY AS incoming(id, video_id, ord)
				WHERE NOT EXISTS (SELECT 1 FROM playlist_items WHERE playlist_id = $1 AND video_id = incoming.video_id)
				ON CONFLICT (playlist_id, video_id) DO NOTHING`, playlistID, itemIDs, videoIDs)
			if err != nil {
				return err
			}
			added, err = result.RowsAffected()
			if err != nil {
				return err
			}
		}
		if !complete {
			return nil
		}
		// Include any edits made during the remote fetch in the import response.
		return model.Query[models.Playlist]().WhereEq("id", playlistID).
			Select("name", "description", "updated_at").On(conn).
			UpdateReturningInto(ctx, playlist, db.Values{"updated_at": db.Raw("clock_timestamp()")})
	})
	if err != nil {
		return 0, err
	}
	return int(added), nil
}

func playlistItems(playlistID string) *model.Builder[models.PlaylistItem] {
	return model.Query[models.PlaylistItem]().WhereEq("playlist_id", playlistID)
}

func (c *postgresClient) GetPlaylistItems(ctx context.Context, playlistID string) ([]models.PlaylistItem, error) {
	return byPosition(playlistItems(playlistID)).With("video.channel").Get(c.context(ctx))
}

func (c *postgresClient) GetWatchLaterItems(ctx context.Context, playlistID string, limit, offset int) ([]models.PlaylistItem, error) {
	query := playlistItems(playlistID).OrderByDesc("created_at").OrderByDesc("id")
	if limit > 0 {
		query = query.Limit(limit)
	}
	return query.Offset(max(0, offset)).With("video.channel").Get(c.context(ctx))
}

func (c *postgresClient) GetPlaylistVideoIDs(ctx context.Context, playlistID string) ([]string, error) {
	return playlistItems(playlistID).Pluck[string](c.context(ctx), "video_id")
}

func (c *postgresClient) SwapPlaylistItemPositions(ctx context.Context, playlistID, videoID, direction string) error {
	if direction != "up" && direction != "down" {
		return errors.New("invalid move direction")
	}
	return c.immediate(ctx, "playlist:"+playlistID, func(conn *stateConn) error {
		items := playlistItems(playlistID).On(conn)
		item, err := items.WhereEq("video_id", videoID).First(ctx)
		if err != nil {
			return err
		}
		query := items.WhereLt("position", item.Position).OrderByDesc("position").OrderByDesc("id")
		if direction == "down" {
			query = byPosition(items.WhereGt("position", item.Position))
		}
		neighbor, err := query.First(ctx)
		if db.IsNotFound(err) {
			return nil
		}
		if err != nil {
			return err
		}
		_, err = items.WhereIn("id", []string{item.ID, neighbor.ID}).Update(ctx, db.Values{
			"position":   db.Raw("CASE WHEN id = ? THEN ?::bigint ELSE ?::bigint END", item.ID, neighbor.Position, item.Position),
			"updated_at": db.Raw("now()"),
		})
		if err != nil {
			return err
		}
		_, err = model.Query[models.Playlist]().On(conn).WhereEq("id", playlistID).Update(ctx, db.Values{"updated_at": db.Raw("now()")})
		return err
	})
}

func (c *postgresClient) CleanupExpiredPlaylistItems(ctx context.Context) (int64, error) {
	expired := model.Query[models.Playlist]().WhereNotNull("ttl_days").
		WhereColumn("id", "=", "playlist_items.playlist_id").
		WhereRaw("playlist_items.created_at < now() - make_interval(days => playlists.ttl_days::int)").Select("id")
	return model.Query[models.PlaylistItem]().WhereExists(expired).Delete(c.context(ctx))
}

// Helper function to create a system playlist with defaults
func NewWatchLaterPlaylist(userID string) *models.Playlist {
	return &models.Playlist{
		UserID:  userID,
		Slug:    "watch-later",
		Name:    "Watch Later",
		System:  true,
		TTLDays: null.Int64From(30),
	}
}

package database

import (
	"cmp"
	"context"
	"database/sql"
	"time"

	"github.com/aarondl/null/v9"
	"github.com/cufee/feedlr-yt/internal/database/models"
	"github.com/pkg/errors"
	"go.laravel.com/db"
)

type PlaylistsClient interface {
	GetPlaylistBySlug(ctx context.Context, userID, slug string) (*models.Playlist, error)
	GetPlaylistByID(ctx context.Context, playlistID string) (*models.Playlist, error)
	GetUserPlaylists(ctx context.Context, userID string) ([]*models.Playlist, error)
	CreatePlaylist(ctx context.Context, playlist *models.Playlist) error
	UpdatePlaylist(ctx context.Context, playlist *models.Playlist) error
	DeletePlaylist(ctx context.Context, playlistID string) error
	AddPlaylistItem(ctx context.Context, playlistID, videoID string) error
	AppendImportedPlaylistItems(ctx context.Context, playlistID string, videoIDs []string, complete bool) (int, error)
	AddPlaylistItemAtPosition(ctx context.Context, playlistID, videoID string, position int) error
	RemovePlaylistItem(ctx context.Context, playlistID, videoID string) error
	GetPlaylistItems(ctx context.Context, playlistID string, o ...PlaylistItemQuery) ([]*models.PlaylistItem, error)
	GetPlaylistItemCount(ctx context.Context, playlistID string) (int64, error)
	GetPlaylistFirstVideoID(ctx context.Context, playlistID string) (string, error)
	GetPlaylistItemByVideoID(ctx context.Context, playlistID, videoID string) (*models.PlaylistItem, error)
	SwapPlaylistItemPositions(ctx context.Context, playlistID, videoID, direction string) error
	IsVideoInPlaylist(ctx context.Context, playlistID, videoID string) (bool, error)
	CleanupExpiredPlaylistItems(ctx context.Context) (int64, error)
	GetMaxPlaylistItemPosition(ctx context.Context, playlistID string) (int, error)
}

// PlaylistItemQuery options
type PlaylistItemQuery func(o *playlistItemQuery)

type playlistItemQuery struct {
	limit           int
	offset          int
	withVideo       bool
	withChannel     bool
	orderByPosition bool
}

type playlistItemQuerySlice []PlaylistItemQuery

func (s playlistItemQuerySlice) opts() playlistItemQuery {
	var q playlistItemQuery
	for _, apply := range s {
		apply(&q)
	}
	return q
}

var PlaylistItem playlistItem

type playlistItem struct{}

func (playlistItem) Limit(n int) PlaylistItemQuery {
	return func(o *playlistItemQuery) {
		o.limit = n
	}
}

func (playlistItem) Offset(n int) PlaylistItemQuery {
	return func(o *playlistItemQuery) {
		o.offset = n
	}
}

func (playlistItem) WithVideo() PlaylistItemQuery {
	return func(o *playlistItemQuery) {
		o.withVideo = true
	}
}

func (playlistItem) WithChannel() PlaylistItemQuery {
	return func(o *playlistItemQuery) {
		o.withChannel = true
	}
}

func (playlistItem) OrderByPosition() PlaylistItemQuery {
	return func(o *playlistItemQuery) {
		o.orderByPosition = true
	}
}

func (c *postgresClient) GetPlaylistBySlug(ctx context.Context, userID, slug string) (*models.Playlist, error) {
	return oneRecord(db.Table("playlists").WhereEq("user_id", userID).WhereEq("slug", slug).First[models.Playlist](c.context(ctx)))
}

func (c *postgresClient) GetPlaylistByID(ctx context.Context, playlistID string) (*models.Playlist, error) {
	return oneRecord(db.Table("playlists").Find[models.Playlist](c.context(ctx), playlistID))
}

func (c *postgresClient) GetUserPlaylists(ctx context.Context, userID string) ([]*models.Playlist, error) {
	return getPointers[models.Playlist](c.context(ctx), db.Table("playlists").
		WhereEq("user_id", userID).WhereEq("system", false).OrderByDesc("updated_at"))
}

func (c *postgresClient) CreatePlaylist(ctx context.Context, playlist *models.Playlist) error {
	if playlist == nil {
		return errors.New("no playlist provided for insertion")
	}
	playlist.ID = ensureID(playlist.ID)
	now := time.Now().UTC()
	playlist.CreatedAt = cmp.Or(playlist.CreatedAt, now)
	playlist.UpdatedAt = cmp.Or(playlist.UpdatedAt, now)
	return db.Table("playlists").Insert(c.context(ctx), db.Values{
		"id": playlist.ID, "created_at": playlist.CreatedAt, "updated_at": playlist.UpdatedAt,
		"user_id": playlist.UserID, "slug": playlist.Slug, "name": playlist.Name,
		"system": playlist.System, "ttl_days": playlist.TTLDays, "max_size": playlist.MaxSize,
		"description": playlist.Description, "youtube_playlist_id": playlist.YoutubePlaylistID,
	})
}

func (c *postgresClient) UpdatePlaylist(ctx context.Context, playlist *models.Playlist) error {
	playlist.UpdatedAt = time.Now().UTC()
	_, err := db.Table("playlists").WhereEq("id", playlist.ID).Update(c.context(ctx), db.Values{
		"name": playlist.Name, "description": playlist.Description,
		"youtube_playlist_id": playlist.YoutubePlaylistID, "updated_at": playlist.UpdatedAt,
	})
	return err
}

func (c *postgresClient) DeletePlaylist(ctx context.Context, playlistID string) error {
	deleted, err := db.Table("playlists").WhereEq("id", playlistID).Delete(c.context(ctx))
	if err == nil && deleted == 0 {
		return errors.Wrap(sql.ErrNoRows, "failed to find playlist")
	}
	return err
}

// AddPlaylistItem trims the playlist to its maximum size and appends videoID
// as one change, serialized with other changes to the same playlist.
func (c *postgresClient) AddPlaylistItem(ctx context.Context, playlistID, videoID string) error {
	return c.immediate(ctx, "playlist:"+playlistID, func(conn *stateConn) error {
		maxSize, err := db.Table("playlists").On(conn).WhereEq("id", playlistID).Value[sql.NullInt64](ctx, "max_size")
		if err != nil {
			return errors.Wrap(err, "failed to find playlist")
		}

		if maxSize.Valid && maxSize.Int64 > 0 {
			// Keep only the newest items that will fit alongside the new video.
			items := db.Table("playlist_items").On(conn).WhereEq("playlist_id", playlistID)
			oldest := items.Select("id").OrderByDesc("created_at").OrderByDesc("id").Offset(int(maxSize.Int64 - 1))
			_, err := items.WhereIn("id", oldest).Delete(ctx)
			if err != nil {
				return errors.Wrap(err, "failed to delete oldest items")
			}
		}

		_, err = conn.ExecContext(ctx, `INSERT INTO playlist_items (id, created_at, updated_at, playlist_id, video_id, position)
			SELECT $1, $2, $2, $3, $4, COALESCE(MAX(position), 0) + 1 FROM playlist_items WHERE playlist_id=$3`,
			ensureID(""), time.Now().UTC(), playlistID, videoID)
		return err
	})
}

func lockPlaylist(ctx context.Context, conn *stateConn, playlistID string) error {
	_, err := conn.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", "playlist:"+playlistID)
	return err
}

// AppendImportedPlaylistItems takes distinct IDs in remote order. Filter out
// concurrent additions before numbering rows, and keep partial imports retryable.
func (c *postgresClient) AppendImportedPlaylistItems(ctx context.Context, playlistID string, videoIDs []string, complete bool) (int, error) {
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
		_, err := db.Table("playlists").On(conn).WhereEq("id", playlistID).Update(ctx, db.Values{"updated_at": db.Raw("clock_timestamp()")})
		return err
	})
	if err != nil {
		return 0, err
	}
	return int(added), nil
}

func (c *postgresClient) AddPlaylistItemAtPosition(ctx context.Context, playlistID, videoID string, position int) error {
	// Ignore duplicates for idempotent imports
	_, err := db.Table("playlist_items").InsertOrIgnore(c.context(ctx), db.Values{
		"id": ensureID(""), "created_at": db.Raw("now()"), "updated_at": db.Raw("now()"),
		"playlist_id": playlistID, "video_id": videoID, "position": position,
	})
	return err
}

func (c *postgresClient) RemovePlaylistItem(ctx context.Context, playlistID, videoID string) error {
	_, err := db.Table("playlist_items").WhereEq("playlist_id", playlistID).WhereEq("video_id", videoID).Delete(c.context(ctx))
	return err
}

func (c *postgresClient) GetPlaylistItems(ctx context.Context, playlistID string, o ...PlaylistItemQuery) ([]*models.PlaylistItem, error) {
	opts := playlistItemQuerySlice(o).opts()
	query := db.Table("playlist_items").WhereEq("playlist_id", playlistID)
	if opts.orderByPosition {
		query = query.OrderBy("position").OrderBy("id")
	} else {
		query = query.OrderByDesc("created_at").OrderByDesc("id")
	}

	if opts.limit > 0 {
		query = query.Limit(opts.limit)
	}
	if opts.offset > 0 {
		query = query.Offset(opts.offset)
	}

	items, err := getPointers[models.PlaylistItem](c.context(ctx), query)
	if err != nil || !opts.withVideo || len(items) == 0 {
		return items, err
	}

	ids := make([]string, len(items))
	byVideo := make(map[string]*models.PlaylistItem, len(items))
	for i, item := range items {
		ids[i] = item.VideoID
		byVideo[item.VideoID] = item
		item.R = &models.PlaylistItemRelations{}
	}
	videoOpts := []VideoQuery{Video.ID(ids...)}
	if opts.withChannel {
		videoOpts = append(videoOpts, Video.WithChannel())
	}
	videos, err := c.FindVideos(ctx, videoOpts...)
	if err != nil {
		return nil, errors.Wrap(err, "failed to load videos")
	}
	for _, video := range videos {
		byVideo[video.ID].R.Video = video
	}

	return items, nil
}

func (c *postgresClient) GetPlaylistItemCount(ctx context.Context, playlistID string) (int64, error) {
	count, err := db.Table("playlist_items").WhereEq("playlist_id", playlistID).Count(c.context(ctx))
	return int64(count), err
}

func (c *postgresClient) GetPlaylistFirstVideoID(ctx context.Context, playlistID string) (string, error) {
	id, err := db.Table("playlist_items").WhereEq("playlist_id", playlistID).
		OrderBy("position").OrderBy("id").Value[string](c.context(ctx), "video_id")
	if db.IsNotFound(err) {
		return "", nil
	}
	return id, err
}

func (c *postgresClient) GetPlaylistItemByVideoID(ctx context.Context, playlistID, videoID string) (*models.PlaylistItem, error) {
	return oneRecord(db.Table("playlist_items").WhereEq("playlist_id", playlistID).
		WhereEq("video_id", videoID).First[models.PlaylistItem](c.context(ctx)))
}

func (c *postgresClient) GetMaxPlaylistItemPosition(ctx context.Context, playlistID string) (int, error) {
	position, err := db.Table("playlist_items").WhereEq("playlist_id", playlistID).Max[sql.NullInt64](c.context(ctx), "position")
	return int(position.Int64), err
}

func (c *postgresClient) SwapPlaylistItemPositions(ctx context.Context, playlistID, videoID, direction string) error {
	if direction != "up" && direction != "down" {
		return errors.New("invalid move direction")
	}
	return c.immediate(ctx, "playlist:"+playlistID, func(conn *stateConn) error {
		items := db.Table("playlist_items").On(conn).WhereEq("playlist_id", playlistID)
		positions := items.Select("id", "position")
		item, err := oneRecord(positions.WhereEq("video_id", videoID).First[models.PlaylistItem](ctx))
		if err != nil {
			return err
		}
		query := positions.WhereLt("position", item.Position).OrderByDesc("position").OrderByDesc("id")
		if direction == "down" {
			query = positions.WhereGt("position", item.Position).OrderBy("position").OrderBy("id")
		}
		neighbor, err := query.First[models.PlaylistItem](ctx)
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
		_, err = db.Table("playlists").On(conn).WhereEq("id", playlistID).Update(ctx, db.Values{"updated_at": db.Raw("now()")})
		return err
	})
}

func (c *postgresClient) IsVideoInPlaylist(ctx context.Context, playlistID, videoID string) (bool, error) {
	return db.Table("playlist_items").WhereEq("playlist_id", playlistID).WhereEq("video_id", videoID).Exists(c.context(ctx))
}

func (c *postgresClient) CleanupExpiredPlaylistItems(ctx context.Context) (int64, error) {
	playlists, err := db.Table("playlists").Select("id", "ttl_days").WhereNotNull("ttl_days").Get[models.Playlist](c.context(ctx))
	if err != nil {
		return 0, errors.Wrap(err, "failed to get playlists with TTL")
	}

	var totalDeleted int64
	for _, playlist := range playlists {
		deleted, err := db.Table("playlist_items").WhereEq("playlist_id", playlist.ID).
			WhereRaw("created_at < now() - make_interval(days => ?::int)", playlist.TTLDays.Int64).Delete(c.context(ctx))
		if err != nil {
			return totalDeleted, errors.Wrap(err, "failed to delete expired items")
		}
		totalDeleted += deleted
	}

	return totalDeleted, nil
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

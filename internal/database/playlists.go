package database

import (
	"context"
	"database/sql"

	"github.com/aarondl/null/v9"
	"github.com/aarondl/sqlboiler/v4/boil"
	"github.com/aarondl/sqlboiler/v4/queries/qm"
	"github.com/cufee/feedlr-yt/internal/database/models"
	"github.com/huandu/go-sqlbuilder"
	"github.com/pkg/errors"
)

type PlaylistsClient interface {
	GetPlaylistBySlug(ctx context.Context, userID, slug string) (*models.Playlist, error)
	GetPlaylistByID(ctx context.Context, playlistID string) (*models.Playlist, error)
	GetUserPlaylists(ctx context.Context, userID string) ([]*models.Playlist, error)
	CreatePlaylist(ctx context.Context, playlist *models.Playlist) error
	UpdatePlaylist(ctx context.Context, playlist *models.Playlist) error
	DeletePlaylist(ctx context.Context, playlistID string) error
	AddPlaylistItem(ctx context.Context, playlistID, videoID string) error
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
	playlist, err := models.Playlists(
		qm.Where(models.PlaylistColumns.UserID+"=?", userID),
		qm.Where(models.PlaylistColumns.Slug+"=?", slug),
	).One(ctx, c.db)
	if err != nil {
		return nil, err
	}

	return playlist, nil
}

func (c *postgresClient) GetPlaylistByID(ctx context.Context, playlistID string) (*models.Playlist, error) {
	return models.FindPlaylist(ctx, c.db, playlistID)
}

func (c *postgresClient) GetUserPlaylists(ctx context.Context, userID string) ([]*models.Playlist, error) {
	return models.Playlists(
		qm.Where(models.PlaylistColumns.UserID+"=?", userID),
		qm.Where(models.PlaylistColumns.System+"=?", false),
		qm.OrderBy(models.PlaylistColumns.UpdatedAt+" DESC"),
	).All(ctx, c.db)
}

func (c *postgresClient) CreatePlaylist(ctx context.Context, playlist *models.Playlist) error {
	return playlist.Insert(ctx, c.db, boil.Infer())
}

func (c *postgresClient) UpdatePlaylist(ctx context.Context, playlist *models.Playlist) error {
	_, err := playlist.Update(ctx, c.db, boil.Whitelist(
		models.PlaylistColumns.Name,
		models.PlaylistColumns.Description,
		models.PlaylistColumns.YoutubePlaylistID,
		models.PlaylistColumns.UpdatedAt,
	))
	return err
}

func (c *postgresClient) DeletePlaylist(ctx context.Context, playlistID string) error {
	playlist, err := models.FindPlaylist(ctx, c.db, playlistID)
	if err != nil {
		return errors.Wrap(err, "failed to find playlist")
	}
	_, err = playlist.Delete(ctx, c.db)
	return err
}

// AddPlaylistItem trims the playlist to its maximum size and appends videoID
// as one change, serialized with other changes to the same playlist.
func (c *postgresClient) AddPlaylistItem(ctx context.Context, playlistID, videoID string) error {
	return c.immediate(ctx, "playlist:"+playlistID, func(conn *stateConn) error {
		playlist, err := models.FindPlaylist(ctx, conn, playlistID)
		if err != nil {
			return errors.Wrap(err, "failed to find playlist")
		}

		if playlist.MaxSize.Valid && playlist.MaxSize.Int64 > 0 {
			count, err := models.PlaylistItems(
				qm.Where(models.PlaylistItemColumns.PlaylistID+"=?", playlistID),
			).Count(ctx, conn)
			if err != nil {
				return errors.Wrap(err, "failed to count playlist items")
			}

			if count >= playlist.MaxSize.Int64 {
				toRemove := count - playlist.MaxSize.Int64 + 1
				oldestItems, err := models.PlaylistItems(
					qm.Where(models.PlaylistItemColumns.PlaylistID+"=?", playlistID),
					qm.OrderBy(models.PlaylistItemColumns.CreatedAt+" ASC"),
					qm.Limit(int(toRemove)),
				).All(ctx, conn)
				if err != nil {
					return errors.Wrap(err, "failed to find oldest items")
				}
				for _, item := range oldestItems {
					_, err := item.Delete(ctx, conn)
					if err != nil {
						return errors.Wrap(err, "failed to delete oldest item")
					}
				}
			}
		}

		var maxPos sql.NullInt64
		if err := conn.QueryRowContext(ctx, "SELECT MAX(position) FROM playlist_items WHERE playlist_id = $1", playlistID).Scan(&maxPos); err != nil {
			return errors.Wrap(err, "failed to get max position")
		}

		item := &models.PlaylistItem{
			PlaylistID: playlistID,
			VideoID:    videoID,
			Position:   maxPos.Int64 + 1,
		}
		return item.Insert(ctx, conn, boil.Infer())
	})
}

func lockPlaylist(ctx context.Context, conn *stateConn, playlistID string) error {
	_, err := conn.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", "playlist:"+playlistID)
	return err
}

func (c *postgresClient) AddPlaylistItemAtPosition(ctx context.Context, playlistID, videoID string, position int) error {
	// Ignore duplicates for idempotent imports
	_, err := c.db.ExecContext(ctx,
		"INSERT INTO playlist_items (id, created_at, updated_at, playlist_id, video_id, position) VALUES ($1, now(), now(), $2, $3, $4) ON CONFLICT DO NOTHING",
		ensureID(""), playlistID, videoID, position,
	)
	return err
}

func (c *postgresClient) RemovePlaylistItem(ctx context.Context, playlistID, videoID string) error {
	_, err := models.PlaylistItems(
		qm.Where(models.PlaylistItemColumns.PlaylistID+"=?", playlistID),
		qm.Where(models.PlaylistItemColumns.VideoID+"=?", videoID),
	).DeleteAll(ctx, c.db)
	return err
}

func (c *postgresClient) GetPlaylistItems(ctx context.Context, playlistID string, o ...PlaylistItemQuery) ([]*models.PlaylistItem, error) {
	opts := playlistItemQuerySlice(o).opts()

	sb := sqlbuilder.
		Select("*").
		From(models.TableNames.PlaylistItems)
	sb = sb.Where(sb.EQ(models.PlaylistItemColumns.PlaylistID, playlistID))

	if opts.orderByPosition {
		sb = sb.OrderByAsc(models.PlaylistItemColumns.Position).OrderByAsc(models.PlaylistItemColumns.ID)
	} else {
		sb = sb.OrderByDesc(models.PlaylistItemColumns.CreatedAt).OrderByDesc(models.PlaylistItemColumns.ID)
	}

	if opts.limit > 0 {
		sb = sb.Limit(opts.limit)
	}
	if opts.offset > 0 {
		sb = sb.Offset(opts.offset)
	}

	q, args := sb.Build()
	items, err := models.PlaylistItems(qm.SQL(q, args...)).All(ctx, c.db)
	if err != nil {
		return nil, err
	}

	if opts.withVideo {
		itemsSlice := []*models.PlaylistItem(items)
		err := models.PlaylistItem{}.L.LoadVideo(ctx, c.db, false, &itemsSlice, nil)
		if err != nil {
			return nil, errors.Wrap(err, "failed to load videos")
		}

		if opts.withChannel {
			var videos []*models.Video
			for _, item := range items {
				if item.R != nil && item.R.Video != nil {
					videos = append(videos, item.R.Video)
				}
			}
			if len(videos) > 0 {
				err := models.Video{}.L.LoadChannel(ctx, c.db, false, &videos, nil)
				if err != nil {
					return nil, errors.Wrap(err, "failed to load channels")
				}
			}
		}
	}

	return items, nil
}

func (c *postgresClient) GetPlaylistItemCount(ctx context.Context, playlistID string) (int64, error) {
	return models.PlaylistItems(
		qm.Where(models.PlaylistItemColumns.PlaylistID+"=?", playlistID),
	).Count(ctx, c.db)
}

func (c *postgresClient) GetPlaylistFirstVideoID(ctx context.Context, playlistID string) (string, error) {
	item, err := models.PlaylistItems(
		qm.Where(models.PlaylistItemColumns.PlaylistID+"=?", playlistID),
		qm.OrderBy(models.PlaylistItemColumns.Position+" ASC"),
		qm.Limit(1),
	).One(ctx, c.db)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		return "", err
	}
	return item.VideoID, nil
}

func (c *postgresClient) GetPlaylistItemByVideoID(ctx context.Context, playlistID, videoID string) (*models.PlaylistItem, error) {
	return models.PlaylistItems(
		qm.Where(models.PlaylistItemColumns.PlaylistID+"=?", playlistID),
		qm.Where(models.PlaylistItemColumns.VideoID+"=?", videoID),
	).One(ctx, c.db)
}

func (c *postgresClient) GetMaxPlaylistItemPosition(ctx context.Context, playlistID string) (int, error) {
	var maxPos sql.NullInt64
	err := c.db.QueryRowContext(ctx,
		"SELECT MAX(position) FROM playlist_items WHERE playlist_id = $1",
		playlistID,
	).Scan(&maxPos)
	if err != nil {
		return 0, err
	}
	if !maxPos.Valid {
		return 0, nil
	}
	return int(maxPos.Int64), nil
}

func (c *postgresClient) SwapPlaylistItemPositions(ctx context.Context, playlistID, videoID, direction string) error {
	if direction != "up" && direction != "down" {
		return errors.New("invalid move direction")
	}
	return c.immediate(ctx, "playlist:"+playlistID, func(conn *stateConn) error {
		var itemID string
		var position int64
		if err := conn.QueryRowContext(ctx, "SELECT id,position FROM playlist_items WHERE playlist_id=$1 AND video_id=$2", playlistID, videoID).Scan(&itemID, &position); err != nil {
			return err
		}
		query := "SELECT id,position FROM playlist_items WHERE playlist_id=$1 AND position<$2 ORDER BY position DESC,id DESC LIMIT 1"
		if direction == "down" {
			query = "SELECT id,position FROM playlist_items WHERE playlist_id=$1 AND position>$2 ORDER BY position ASC,id ASC LIMIT 1"
		}
		var neighborID string
		var neighborPosition int64
		if err := conn.QueryRowContext(ctx, query, playlistID, position).Scan(&neighborID, &neighborPosition); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}
		if _, err := conn.ExecContext(ctx, "UPDATE playlist_items SET position=$1,updated_at=now() WHERE id=$2", neighborPosition, itemID); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, "UPDATE playlist_items SET position=$1,updated_at=now() WHERE id=$2", position, neighborID); err != nil {
			return err
		}
		_, err := conn.ExecContext(ctx, "UPDATE playlists SET updated_at=now() WHERE id=$1", playlistID)
		return err
	})
}

func (c *postgresClient) IsVideoInPlaylist(ctx context.Context, playlistID, videoID string) (bool, error) {
	exists, err := models.PlaylistItems(
		qm.Where(models.PlaylistItemColumns.PlaylistID+"=?", playlistID),
		qm.Where(models.PlaylistItemColumns.VideoID+"=?", videoID),
	).Exists(ctx, c.db)
	return exists, err
}

func (c *postgresClient) CleanupExpiredPlaylistItems(ctx context.Context) (int64, error) {
	playlists, err := models.Playlists(
		qm.Where(models.PlaylistColumns.TTLDays+" IS NOT NULL"),
	).All(ctx, c.db)
	if err != nil {
		return 0, errors.Wrap(err, "failed to get playlists with TTL")
	}

	var totalDeleted int64
	for _, playlist := range playlists {
		if !playlist.TTLDays.Valid {
			continue
		}

		result, err := c.db.ExecContext(ctx,
			"DELETE FROM playlist_items WHERE playlist_id = $1 AND created_at < now() - make_interval(days => $2::int)",
			playlist.ID, playlist.TTLDays.Int64,
		)
		if err != nil {
			return totalDeleted, errors.Wrap(err, "failed to delete expired items")
		}
		deleted, _ := result.RowsAffected()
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

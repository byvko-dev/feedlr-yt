package database

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"

	"github.com/cufee/feedlr-yt/internal/database/models"
	"github.com/cufee/feedlr-yt/internal/watchstate"
	"go.laravel.com/db"
	"go.laravel.com/model"
)

type stateConn = db.DB

type FrontendStateClient interface {
	SetWatchLaterMembership(context.Context, string, string, bool) ([]string, error)
	SetPlaylistMembership(context.Context, string, string, string, bool) ([]string, error)
	PatchViewState(context.Context, string, string, ViewStatePatch) (ViewState, error)
	PatchUserSettings(context.Context, string, SettingsPatch) error
}

type ViewStatePatch struct {
	Progress       *int
	Hidden         *bool
	DeferMissingTV bool
}

type ViewState struct {
	Progress int
	Hidden   bool
	Pending  bool
}

type SettingsPatch struct {
	SponsorEnabled       *bool
	SponsorCategories    *[]string
	TVSkipDisabled       *bool
	PodcastEnabled       *bool
	PodcastCategories    *[]string
	Volume               *int
	TogglePodcastEnabled bool
}

// GetOrCreateUserSettings resolves simultaneous first visits without replacing
// a record another request has already initialized or edited.
func (c *postgresClient) GetOrCreateUserSettings(ctx context.Context, userID string, defaults []byte) (*models.Setting, error) {
	var record models.Setting
	err := c.immediate(ctx, "user:"+userID, func(conn *stateConn) error {
		var err error
		record, _, err = model.FirstOrCreate[models.Setting](conn.Context(ctx),
			db.Values{"user_id": userID}, db.Values{"id": ensureID(""), "data": defaults})
		return err
	})
	return oneRecord(record, err)
}

// PatchUserSettings updates only submitted preferences under the database lock.
// In particular, a concurrent volume save cannot replace a category edit.
func (c *postgresClient) PatchUserSettings(ctx context.Context, userID string, patch SettingsPatch) error {
	return c.immediate(ctx, "user:"+userID, func(conn *stateConn) error {
		settings := model.Query[models.Setting]().On(conn)
		record, err := oneRecord(settings.WhereEq("user_id", userID).First(ctx))
		if err != nil {
			return err
		}
		var prefs map[string]any
		decoder := json.NewDecoder(bytes.NewReader(record.Data))
		decoder.UseNumber() // Preserve numbers in unknown preferences without rounding through float64.
		if err := decoder.Decode(&prefs); err != nil {
			return err
		}
		if len(bytes.TrimSpace(record.Data[decoder.InputOffset():])) != 0 {
			return fmt.Errorf("unexpected data after user settings")
		}
		if prefs == nil {
			prefs = make(map[string]any)
		}
		group := func(name string) (map[string]any, error) {
			if prefs[name] == nil {
				prefs[name] = make(map[string]any)
			}
			fields, ok := prefs[name].(map[string]any)
			if !ok {
				return nil, fmt.Errorf("expected %s settings to be an object", name)
			}
			return fields, nil
		}
		if patch.Volume != nil {
			prefs["PlayerVolume"] = *patch.Volume
		}
		if patch.SponsorEnabled != nil || patch.SponsorCategories != nil || patch.TVSkipDisabled != nil {
			sponsor, err := group("SponsorBlock")
			if err != nil {
				return err
			}
			if patch.SponsorEnabled != nil {
				sponsor["SponsorBlockEnabled"] = *patch.SponsorEnabled
			}
			if patch.SponsorCategories != nil {
				sponsor["SelectedSponsorBlockCategories"] = *patch.SponsorCategories
			}
			if patch.TVSkipDisabled != nil {
				sponsor["TVSkipDisabled"] = *patch.TVSkipDisabled
			}
		}
		if patch.PodcastEnabled != nil || patch.PodcastCategories != nil || patch.TogglePodcastEnabled {
			podcast, err := group("PodcastSegments")
			if err != nil {
				return err
			}
			if patch.TogglePodcastEnabled {
				current, ok := podcast["Enabled"].(bool)
				if !ok && podcast["Enabled"] != nil {
					return fmt.Errorf("expected PodcastSegments.Enabled to be a boolean")
				}
				// Missing and null legacy values default to enabled.
				podcast["Enabled"] = ok && !current
			}
			if patch.PodcastEnabled != nil {
				podcast["Enabled"] = *patch.PodcastEnabled
			}
			if patch.PodcastCategories != nil {
				podcast["SelectedCategories"] = *patch.PodcastCategories
			}
		}
		data, err := json.Marshal(prefs)
		if err != nil {
			return err
		}
		_, err = settings.WhereEq("id", record.ID).Update(ctx, db.Values{"data": data, "updated_at": db.Raw("updated_at")})
		return err
	})
}

// immediate runs change in one transaction that holds a transaction-scoped
// advisory lock on lock. Changes that read and then write the same state take
// the same lock, so they serialize across replicas as they did when SQLite
// allowed a single writer.
func (c *postgresClient) immediate(ctx context.Context, lock string, change func(*stateConn) error) error {
	return db.Transaction(c.context(ctx), func(ctx context.Context) error {
		if _, err := db.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended(?, 0))", lock); err != nil {
			return err
		}
		return change(db.From(ctx))
	})
}

func (c *postgresClient) SetWatchLaterMembership(ctx context.Context, userID, mediaID string, present bool) (affected []string, err error) {
	err = c.immediate(ctx, "user:"+userID, func(conn *stateConn) error {
		playlists := model.Query[models.Playlist]().On(conn)
		p, findErr := oneRecord(playlists.WhereEq("user_id", userID).WhereEq("slug", "watch-later").First(ctx))
		if IsErrNotFound(findErr) {
			if !present {
				affected = []string{mediaID}
				return nil
			}
			p = NewWatchLaterPlaylist(userID)
			p.ID = ensureID(p.ID)
			if findErr = model.Create(conn.Context(ctx), p); findErr != nil {
				return findErr
			}
		} else if findErr != nil {
			return findErr
		}
		affected, findErr = setMembership(ctx, conn, p, mediaID, present)
		return findErr
	})
	return
}

func (c *postgresClient) SetPlaylistMembership(ctx context.Context, userID, playlistID, mediaID string, present bool) (affected []string, err error) {
	err = c.immediate(ctx, "user:"+userID, func(conn *stateConn) error {
		p, findErr := oneRecord(userPlaylists(userID).On(conn).Find(ctx, playlistID))
		if findErr != nil {
			return findErr
		}
		affected, findErr = setMembership(ctx, conn, p, mediaID, present)
		return findErr
	})
	return
}

func setMembership(ctx context.Context, conn *stateConn, p *models.Playlist, mediaID string, present bool) ([]string, error) {
	affected := []string{mediaID}
	if err := lockPlaylist(ctx, conn, p.ID); err != nil {
		return nil, err
	}
	items := db.Table("playlist_items").On(conn).WhereEq("playlist_id", p.ID)
	item := items.WhereEq("video_id", mediaID)
	exists, err := item.Exists(ctx)
	if err != nil {
		return nil, err
	}
	if exists == present {
		return affected, nil
	}
	if !present {
		if _, err := item.Delete(ctx); err != nil {
			return nil, err
		}
	} else {
		available, err := db.Table("videos").On(conn).WhereEq("id", mediaID).Exists(ctx)
		if err != nil {
			return nil, err
		}
		if !available {
			return nil, sql.ErrNoRows
		}
		if p.MaxSize.Valid && p.MaxSize.Int64 > 0 {
			count, err := items.Count(ctx)
			if err != nil {
				return nil, err
			}
			if n := count - int(p.MaxSize.Int64) + 1; n > 0 {
				oldest, err := items.OrderBy("created_at").OrderBy("id").Limit(n).Pluck[string](ctx, "video_id")
				if err != nil {
					return nil, err
				}
				if _, err := items.WhereIn("video_id", oldest).Delete(ctx); err != nil {
					return nil, err
				}
				affected = append(affected, oldest...)
			}
		}
		if _, err := conn.Exec(ctx, `INSERT INTO playlist_items(id, playlist_id, video_id, position, created_at, updated_at)
			SELECT ?, ?, ?, COALESCE(MAX(position), -1) + 1, now(), now() FROM playlist_items WHERE playlist_id = ?`,
			ensureID(""), p.ID, mediaID, p.ID); err != nil {
			return nil, err
		}
	}
	_, err = db.Table("playlists").On(conn).WhereEq("id", p.ID).Update(ctx, db.Values{"updated_at": db.Raw("now()")})
	return affected, err
}

func (c *postgresClient) PatchViewState(ctx context.Context, userID, mediaID string, patch ViewStatePatch) (state ViewState, err error) {
	err = c.immediate(ctx, "user:"+userID, func(conn *stateConn) error {
		duration, err := db.Table("videos").On(conn).WhereEq("id", mediaID).Value[int](ctx, "duration")
		if IsErrNotFound(err) {
			if patch.DeferMissingTV && patch.Progress != nil {
				state.Pending = true
				_, err = conn.Exec(ctx, `INSERT INTO pending_tv_progress (user_id, video_id, progress)
					VALUES (?, ?, ?) ON CONFLICT (user_id, video_id) DO UPDATE
					SET progress = excluded.progress, observed_at = excluded.observed_at`, userID, mediaID, *patch.Progress)
				return err
			}
			return sql.ErrNoRows
		}
		if err != nil {
			return err
		}
		views := db.Table("views").On(conn)
		err = views.WhereEq("user_id", userID).WhereEq("video_id", mediaID).
			Select("progress").SelectRaw("COALESCE(hidden, false) AS hidden").FirstInto(ctx, &state)
		if err != nil && !IsErrNotFound(err) {
			return err
		}
		// The cache can fill before the importer finishes. A new progress
		// write supersedes the pending position; a hide alone must retain it.
		if IsErrNotFound(err) {
			pending, err := takeTVProgress(ctx, conn, userID, mediaID)
			if err != nil && !IsErrNotFound(err) {
				return err
			}
			if err == nil && patch.Progress == nil {
				patch.Progress = &pending.Progress
			}
		}
		if patch.Progress != nil {
			state.Progress = max(0, *patch.Progress)
		}
		if patch.Hidden != nil {
			state.Hidden = *patch.Hidden
		}
		_, err = views.Upsert(ctx, []db.Values{{
			"id": ensureID(""), "user_id": userID, "video_id": mediaID, "progress": state.Progress, "hidden": state.Hidden,
			"created_at": db.Raw("now()"), "updated_at": db.Raw("now()"),
		}}, []string{"user_id", "video_id"}, []string{"progress", "hidden", "updated_at"})
		if err != nil {
			return err
		}
		if patch.Progress != nil {
			return removeCompletedWatchLater(ctx, conn, userID, mediaID, state.Progress, duration)
		}
		return nil
	})
	return
}

func removeCompletedWatchLater(ctx context.Context, conn *stateConn, userID, mediaID string, progress, duration int) error {
	if !watchstate.IsCompleted(progress, duration) {
		return nil
	}
	watchLater := db.Table("playlists").Select("id").WhereEq("user_id", userID).WhereEq("slug", "watch-later")
	_, err := db.Table("playlist_items").On(conn).WhereEq("video_id", mediaID).WhereIn("playlist_id", watchLater).Delete(ctx)
	return err
}

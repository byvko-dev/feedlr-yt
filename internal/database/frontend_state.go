package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/cufee/feedlr-yt/internal/database/models"
	"github.com/cufee/feedlr-yt/internal/watchstate"
	"go.laravel.com/db"
)

type stateConn = db.DB

type FrontendStateClient interface {
	SetWatchLaterMembership(context.Context, string, string, bool) ([]string, error)
	SetPlaylistMembership(context.Context, string, string, string, bool) ([]string, error)
	PatchViewState(context.Context, string, string, ViewStatePatch) (ViewState, error)
	PatchUserSettings(context.Context, string, SettingsPatch) error
}

type ViewStatePatch struct {
	Progress *int
	Hidden   *bool
}

type ViewState struct {
	Progress int
	Hidden   bool
}

type SettingsPatch struct {
	SponsorEnabled          *bool
	SponsorCategories       *[]string
	PodcastEnabled          *bool
	PodcastCategories       *[]string
	Volume                  *int
	FeedMode                *string
	ToggleSponsorEnabled    bool
	TogglePodcastEnabled    bool
	ToggleSponsorCategory   string
	TogglePodcastCategory   string
	SponsorCategoryDefaults []string
	PodcastCategoryDefaults []string
}

// GetOrCreateUserSettings resolves simultaneous first visits without replacing
// a record another request has already initialized or edited.
func (c *postgresClient) GetOrCreateUserSettings(ctx context.Context, userID string, defaults []byte) (record *models.Setting, err error) {
	err = c.immediate(ctx, "user:"+userID, func(conn *stateConn) error {
		settings := db.Table("settings").On(conn)
		record, err = oneRecord(settings.WhereEq("user_id", userID).First[models.Setting](ctx))
		if !IsErrNotFound(err) {
			return err
		}
		now := time.Now().UTC()
		record, err = oneRecord(settings.InsertReturning[models.Setting](ctx, db.Values{
			"id": ensureID(""), "user_id": userID, "data": defaults, "created_at": now, "updated_at": now,
		}))
		return err
	})
	return
}

// PatchUserSettings updates only submitted preferences under the database lock.
// In particular, a concurrent volume save cannot replace a category edit.
func (c *postgresClient) PatchUserSettings(ctx context.Context, userID string, patch SettingsPatch) error {
	return c.immediate(ctx, "user:"+userID, func(conn *stateConn) error {
		record, err := oneRecord(db.Table("settings").On(conn).WhereEq("user_id", userID).First[models.Setting](ctx))
		if err != nil {
			return err
		}
		var settings map[string]json.RawMessage
		if err = json.Unmarshal(record.Data, &settings); err != nil {
			return err
		}
		if settings == nil {
			settings = make(map[string]json.RawMessage)
		}
		set := func(group, field string, value any) error {
			var fields map[string]json.RawMessage
			if raw := settings[group]; len(raw) > 0 {
				if err := json.Unmarshal(raw, &fields); err != nil {
					return err
				}
			}
			if fields == nil {
				fields = make(map[string]json.RawMessage)
			}
			encoded, err := json.Marshal(value)
			if err != nil {
				return err
			}
			fields[field] = encoded
			settings[group], err = json.Marshal(fields)
			return err
		}
		read := func(group, field string, value any) (bool, error) {
			var fields map[string]json.RawMessage
			if raw := settings[group]; len(raw) > 0 {
				if err := json.Unmarshal(raw, &fields); err != nil {
					return false, err
				}
			}
			raw := fields[field]
			if len(raw) == 0 || string(raw) == "null" {
				return false, nil
			}
			return true, json.Unmarshal(raw, value)
		}
		for _, toggle := range []struct {
			enabled      bool
			group, field string
		}{{patch.ToggleSponsorEnabled, "SponsorBlock", "SponsorBlockEnabled"}, {patch.TogglePodcastEnabled, "PodcastSegments", "Enabled"}} {
			if !toggle.enabled {
				continue
			}
			current := true
			if _, err := read(toggle.group, toggle.field, &current); err != nil {
				return err
			}
			if err := set(toggle.group, toggle.field, !current); err != nil {
				return err
			}
		}
		for _, toggle := range []struct {
			category, group, field string
			defaults               []string
		}{{patch.ToggleSponsorCategory, "SponsorBlock", "SelectedSponsorBlockCategories", patch.SponsorCategoryDefaults}, {patch.TogglePodcastCategory, "PodcastSegments", "SelectedCategories", patch.PodcastCategoryDefaults}} {
			if toggle.category == "" {
				continue
			}
			current := append([]string{}, toggle.defaults...)
			if _, err := read(toggle.group, toggle.field, &current); err != nil {
				return err
			}
			changed := []string{}
			found := false
			for _, category := range current {
				if category == toggle.category {
					found = true
				} else {
					changed = append(changed, category)
				}
			}
			if !found {
				changed = append(changed, toggle.category)
			}
			if err := set(toggle.group, toggle.field, changed); err != nil {
				return err
			}
		}
		if patch.SponsorEnabled != nil {
			if err = set("SponsorBlock", "SponsorBlockEnabled", *patch.SponsorEnabled); err != nil {
				return err
			}
		}
		if patch.SponsorCategories != nil {
			if err = set("SponsorBlock", "SelectedSponsorBlockCategories", *patch.SponsorCategories); err != nil {
				return err
			}
		}
		if patch.PodcastEnabled != nil {
			if err = set("PodcastSegments", "Enabled", *patch.PodcastEnabled); err != nil {
				return err
			}
		}
		if patch.PodcastCategories != nil {
			if err = set("PodcastSegments", "SelectedCategories", *patch.PodcastCategories); err != nil {
				return err
			}
		}
		if patch.Volume != nil {
			settings["PlayerVolume"], err = json.Marshal(*patch.Volume)
			if err != nil {
				return err
			}
		}
		if patch.FeedMode != nil {
			settings["FeedMode"], err = json.Marshal(*patch.FeedMode)
			if err != nil {
				return err
			}
		}
		record.Data, err = json.Marshal(settings)
		if err != nil {
			return err
		}
		_, err = db.Table("settings").On(conn).WhereEq("id", record.ID).Update(ctx, db.Values{"data": record.Data})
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
		playlists := db.Table("playlists").On(conn)
		p, findErr := oneRecord(playlists.WhereEq("user_id", userID).WhereEq("slug", "watch-later").First[models.Playlist](ctx))
		if IsErrNotFound(findErr) {
			if !present {
				affected = []string{mediaID}
				return nil
			}
			p = NewWatchLaterPlaylist(userID)
			p.ID = ensureID(p.ID)
			now := time.Now().UTC()
			if findErr = playlists.Insert(ctx, db.Values{
				"id": p.ID, "user_id": p.UserID, "slug": p.Slug, "name": p.Name, "system": p.System,
				"ttl_days": p.TTLDays, "max_size": p.MaxSize, "created_at": now, "updated_at": now,
			}); findErr != nil {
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
		p, findErr := oneRecord(db.Table("playlists").On(conn).WhereEq("user_id", userID).WhereEq("system", false).Find[models.Playlist](ctx, playlistID))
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
		if patch.Progress != nil && watchstate.IsCompleted(state.Progress, duration) {
			watchLater := db.Table("playlists").Select("id").WhereEq("user_id", userID).WhereEq("slug", "watch-later")
			_, err = db.Table("playlist_items").On(conn).WhereEq("video_id", mediaID).WhereIn("playlist_id", watchLater).Delete(ctx)
		}
		return err
	})
	return
}

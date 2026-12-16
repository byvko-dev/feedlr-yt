package webapi

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/cufee/feedlr-yt/internal/database"
	"github.com/cufee/feedlr-yt/internal/logic"
	"github.com/cufee/feedlr-yt/internal/types"
	"go.laravel.com/validation"
	"go.laravel.com/validation/rule"
	"go.laravel.com/web"
)

var youtubeID = regexp.MustCompile(`^[A-Za-z0-9_-]{11}$`)

// Apply Laravel rules after strict JSON decoding, preserving the API's first-field error.
func validatedBody[T any](r *web.Request, req *T, fields ...validation.FieldRules) error {
	if err := body(r, req); err != nil {
		return err
	}
	failures, err := validation.Validate(r, req, fields...)
	if err != nil {
		return err
	}
	if len(failures) > 0 {
		return invalid(failures[0].Field, failures[0].Messages[0])
	}
	return nil
}

func (a *API) logout(r *web.Request) (*web.Response, error) {
	if s := currentSession(r); s.Valid() && a.sessions != nil {
		if err := a.sessions.Delete(r, s.ID()); err != nil && !database.IsErrNotFound(err) {
			return nil, err
		}
	}
	host := os.Getenv("COOKIE_DOMAIN")
	return web.NoContent().WithCookie(&http.Cookie{
		Name: "session_id", Path: "/", Domain: strings.Split(host, ":")[0],
		HttpOnly: true, Secure: !strings.Contains(host, "localhost"), SameSite: http.SameSiteLaxMode,
		Expires: time.Unix(1, 0), MaxAge: -1,
	}), nil
}

func (a *API) ensureMedia(ctx context.Context, id string) error {
	if _, err := a.db.GetVideoByID(ctx, id); err == nil {
		return nil
	} else if !database.IsErrNotFound(err) {
		return err
	}
	if !youtubeID.MatchString(id) {
		return fail(404, "not_found", "This media item is unavailable")
	}
	if a.library.YouTube == nil {
		return fail(503, "youtube_unavailable", "YouTube is unavailable")
	}
	if err := a.library.EnsureVideoCached(ctx, id); err != nil {
		return fail(502, "media_unavailable", "This video could not be loaded")
	}
	return nil
}

func (a *API) setWatchLater(r *web.Request) (*web.Response, error) {
	var req struct {
		Present *bool `json:"present"`
	}
	if err := validatedBody(r, &req, rule.Field(&req.Present, rule.Required.Message("Choose whether this item should be saved"))); err != nil {
		return nil, err
	}
	id := r.PathValue("id")
	if *req.Present {
		if err := a.ensureMedia(r, id); err != nil {
			return nil, err
		}
	}
	affected, err := a.db.SetWatchLaterMembership(r, viewer(r), id, *req.Present)
	if err != nil {
		return nil, err
	}
	return web.JSON(map[string]any{"mediaId": id, "present": *req.Present, "affectedIds": affected}), nil
}

func (a *API) patchMedia(r *web.Request) (*web.Response, error) {
	var req struct {
		Progress  *int  `json:"progressSeconds"`
		Hidden    *bool `json:"hidden"`
		Completed *bool `json:"completed"`
		Volume    *int  `json:"volume"`
	}
	if err := validatedBody(r, &req,
		rule.Field(&req.Progress, rule.Between(0, 315360000).Message("Use a nonnegative position in seconds")),
		rule.Field(&req.Volume, rule.Between(0, 100).Message("Use a volume from 0 to 100")),
	); err != nil {
		return nil, err
	}
	if req.Progress == nil && req.Hidden == nil && req.Completed == nil && req.Volume == nil {
		return nil, invalid("state", "Submit a progress, visibility, completion or volume change")
	}
	if req.Completed != nil && req.Progress != nil {
		return nil, invalid("completed", "Submit completion or progress, rather than both")
	}
	id, userID := r.PathValue("id"), viewer(r)
	if err := a.ensureMedia(r, id); err != nil {
		return nil, err
	}
	if req.Completed != nil {
		progress := 0
		if *req.Completed {
			v, err := a.db.GetVideoByID(r, id)
			if err != nil {
				return nil, err
			}
			// A positive position also records manually watched items whose
			// duration is not yet known, as the original card action did.
			progress = max(int(v.Duration)+1, 1)
		}
		req.Progress = &progress
	}
	if req.Progress != nil || req.Hidden != nil {
		if _, err := a.db.PatchViewState(r, userID, id, database.ViewStatePatch{Progress: req.Progress, Hidden: req.Hidden}); err != nil {
			return nil, err
		}
	}
	if req.Volume != nil {
		if _, err := logic.GetUserSettings(r, a.db, userID); err != nil {
			return nil, err
		}
		if err := a.db.PatchUserSettings(r, userID, database.SettingsPatch{Volume: req.Volume}); err != nil {
			return nil, err
		}
	}
	return web.NoContent(), nil
}

func (a *API) subscribe(r *web.Request) (*web.Response, error) {
	var req struct {
		ChannelID string `json:"channelId"`
		FeedURL   string `json:"feedUrl"`
	}
	if err := body(r, &req); err != nil {
		return nil, err
	}
	if (req.ChannelID == "") == (req.FeedURL == "") {
		return nil, invalid("channelId", "Submit a channel ID or an RSS feed URL")
	}
	userID := viewer(r)
	if req.FeedURL != "" {
		if _, err := a.library.NewPodcastSubscription(r, userID, strings.TrimSpace(req.FeedURL)); err != nil {
			if errors.Is(err, logic.ErrInvalidFeedURL) {
				return nil, invalid("feedUrl", "Enter an HTTP or HTTPS podcast RSS feed URL")
			}
			return nil, fail(502, "feed_unavailable", "The podcast feed could not be loaded")
		}
		return web.NoContent(), nil
	}
	exists, err := a.library.SubscriptionExists(r, userID, req.ChannelID)
	if err != nil {
		return nil, err
	}
	if exists {
		return web.NoContent(), nil
	}
	if a.library.YouTube == nil {
		if _, err = a.db.GetPodcastShow(r, req.ChannelID); err != nil {
			return nil, fail(503, "youtube_unavailable", "YouTube is unavailable")
		}
	}
	if _, err = a.library.NewSubscription(r, userID, req.ChannelID); err != nil {
		if present, e := a.library.SubscriptionExists(r, userID, req.ChannelID); e != nil || !present {
			return nil, fail(502, "subscribe_failed", "The subscription could not be added")
		}
	}
	return web.NoContent(), nil
}

func (a *API) openPodcast(r *web.Request) (*web.Response, error) {
	var req struct {
		FeedURL string `json:"feedUrl"`
	}
	if err := validatedBody(r, &req, rule.Field(&req.FeedURL, rule.Required.Message("Enter a podcast RSS feed URL"))); err != nil {
		return nil, err
	}
	req.FeedURL = strings.TrimSpace(req.FeedURL)
	if aliases, ok := a.db.(database.PodcastFeedAliasesClient); ok {
		if id, err := aliases.GetPodcastFeedAlias(r, req.FeedURL); err == nil {
			return web.JSON(map[string]string{"channelId": id}), nil
		} else if !database.IsErrNotFound(err) {
			return nil, err
		}
	}
	if show, err := a.db.GetPodcastShowByFeedURL(r, req.FeedURL); err == nil {
		return web.JSON(map[string]string{"channelId": show.ChannelID}), nil
	} else if !database.IsErrNotFound(err) {
		return nil, err
	}
	id, err := a.library.OpenPodcast(r, req.FeedURL)
	if err != nil {
		if errors.Is(err, logic.ErrInvalidFeedURL) {
			return nil, invalid("feedUrl", "Enter an HTTP or HTTPS podcast RSS feed URL")
		}
		return nil, fail(502, "feed_unavailable", "This podcast feed could not be loaded")
	}
	return web.JSON(map[string]string{"channelId": id}), nil
}

func (a *API) unsubscribe(r *web.Request) (*web.Response, error) {
	if err := a.library.DeleteSubscription(r, viewer(r), r.PathValue("id")); err != nil {
		return nil, err
	}
	return web.NoContent(), nil
}

func (a *API) subscriptionFilter(r *web.Request) (*web.Response, error) {
	var req struct {
		Filter string `json:"filter"`
	}
	const message = "Choose all, videos or streams"
	if err := validatedBody(r, &req, rule.Field(&req.Filter, rule.Required.Message(message), rule.In("all", "videos", "streams").Message(message))); err != nil {
		return nil, err
	}
	if err := a.library.UpdateSubscriptionFilter(r, viewer(r), r.PathValue("id"), types.VideoFilter(req.Filter)); err != nil {
		return nil, err
	}
	return web.NoContent(), nil
}

func (a *API) refreshChannel(r *web.Request) (*web.Response, error) {
	id := r.PathValue("id")
	if _, err := a.db.GetChannel(r, id); err != nil {
		return nil, err
	}
	if a.library.YouTube == nil {
		if _, err := a.db.GetPodcastShow(r, id); err != nil {
			return nil, fail(503, "youtube_unavailable", "YouTube is unavailable")
		}
	}
	ctx, cancel := context.WithTimeout(r, 60*time.Second)
	defer cancel()
	if _, err := a.library.RefreshChannelFeed(ctx, id); err != nil {
		if errors.Is(err, logic.ErrRefreshTooSoon) {
			return nil, fail(409, "refresh_too_soon", "This channel was refreshed recently")
		}
		return nil, fail(502, "refresh_failed", "This feed could not be refreshed")
	}
	return web.NoContent(), nil
}

func (a *API) playlistResult(r *web.Request, id string, status int) (*web.Response, error) {
	p, err := a.library.GetPlaylistPageProps(r, viewer(r), id)
	if err != nil {
		return nil, err
	}
	return web.JSON(playlistDTO(p.Playlist)).WithStatus(status), nil
}

func (a *API) createPlaylist(r *web.Request) (*web.Response, error) {
	var req struct {
		Name        string `json:"name"`
		Description string `json:"description"`
	}
	if err := body(r, &req); err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.Name) == "" || len(req.Name) > 200 {
		return nil, invalid("name", "Enter a playlist name up to 200 characters")
	}
	if len(req.Description) > 4000 {
		return nil, invalid("description", "Use at most 4000 characters")
	}
	p, err := a.library.CreateUserPlaylist(r, viewer(r), req.Name, req.Description)
	if err != nil {
		return nil, err
	}
	return a.playlistResult(r, p.ID, http.StatusCreated)
}

func (a *API) updatePlaylist(r *web.Request) (*web.Response, error) {
	p, err := a.ownedPlaylist(r, true)
	if err != nil {
		return nil, err
	}
	var req struct {
		Name        *string `json:"name"`
		Description *string `json:"description"`
	}
	if err := body(r, &req); err != nil {
		return nil, err
	}
	if req.Name == nil && req.Description == nil {
		return nil, invalid("name", "Submit a name or description change")
	}
	if req.Name != nil {
		if strings.TrimSpace(*req.Name) == "" || len(*req.Name) > 200 {
			return nil, invalid("name", "Enter a playlist name up to 200 characters")
		}
		p.Name = *req.Name
	}
	if req.Description != nil {
		if len(*req.Description) > 4000 {
			return nil, invalid("description", "Use at most 4000 characters")
		}
		p.Description = *req.Description
	}
	if err = a.library.UpdateUserPlaylist(r, viewer(r), p.ID, p.Name, p.Description); err != nil {
		return nil, err
	}
	return a.playlistResult(r, p.ID, http.StatusOK)
}

func (a *API) deletePlaylist(r *web.Request) (*web.Response, error) {
	p, err := a.ownedPlaylist(r, true)
	if err != nil {
		return nil, err
	}
	if err = a.library.DeleteUserPlaylist(r, viewer(r), p.ID); err != nil {
		return nil, err
	}
	return web.NoContent(), nil
}

func (a *API) importPlaylist(r *web.Request) (*web.Response, error) {
	var req struct {
		URL string `json:"url"`
	}
	if err := body(r, &req); err != nil {
		return nil, err
	}
	id, ok := logic.PlaylistIDFromURL(req.URL)
	if !ok {
		return nil, invalid("url", "Enter a YouTube playlist URL or ID")
	}
	if a.library.YouTube == nil {
		return nil, fail(503, "youtube_unavailable", "YouTube is unavailable")
	}
	ctx, cancel := context.WithTimeout(r, 60*time.Second)
	defer cancel()
	created, err := a.library.ImportYouTubePlaylist(ctx, viewer(r), id)
	if err != nil {
		e := &apiError{status: 502, code: "import_failed", message: "The playlist could not be fully imported"}
		if created != "" {
			e.fields = map[string]string{"playlistId": created}
		}
		return nil, e
	}
	return a.playlistResult(r, created, http.StatusCreated)
}

func (a *API) syncPlaylist(r *web.Request) (*web.Response, error) {
	p, err := a.ownedPlaylist(r, true)
	if err != nil {
		return nil, err
	}
	if !p.YoutubePlaylistID.Valid {
		return nil, fail(409, "not_imported", "This playlist has no YouTube source")
	}
	if a.library.YouTube == nil {
		return nil, fail(503, "youtube_unavailable", "YouTube is unavailable")
	}
	ctx, cancel := context.WithTimeout(r, 60*time.Second)
	defer cancel()
	if _, err = a.library.SyncYouTubePlaylist(ctx, viewer(r), p.ID); err != nil {
		if errors.Is(err, logic.ErrSyncTooSoon) {
			return nil, fail(409, "sync_too_soon", "This playlist was synchronized recently")
		}
		return nil, fail(502, "sync_failed", "The playlist could not be fully synchronized")
	}
	return web.NoContent(), nil
}

func videoIDInput(input string) (string, bool) {
	input = strings.TrimSpace(input)
	if youtubeID.MatchString(input) {
		return input, true
	}
	u, err := url.Parse(input)
	if err != nil || u == nil || (u.Scheme != "https" && u.Scheme != "http") {
		return "", false
	}
	host := strings.ToLower(u.Hostname())
	if host != "youtube.com" && host != "www.youtube.com" && host != "m.youtube.com" && host != "music.youtube.com" && host != "youtu.be" {
		return "", false
	}
	id, ok := logic.VideoIDFromURL(input)
	return id, ok && youtubeID.MatchString(id)
}

func (a *API) addPlaylistItem(r *web.Request) (*web.Response, error) {
	if _, err := a.ownedPlaylist(r, true); err != nil {
		return nil, err
	}
	var req struct {
		MediaID string `json:"mediaId"`
		URL     string `json:"url"`
	}
	if err := body(r, &req); err != nil {
		return nil, err
	}
	if (req.MediaID == "") == (req.URL == "") {
		return nil, invalid("mediaId", "Submit a media ID or YouTube URL")
	}
	if req.URL != "" {
		id, ok := videoIDInput(req.URL)
		if !ok {
			return nil, invalid("url", "Enter a valid YouTube video URL")
		}
		req.MediaID = id
	}
	if err := a.ensureMedia(r, req.MediaID); err != nil {
		return nil, err
	}
	if _, err := a.db.SetPlaylistMembership(r, viewer(r), r.PathValue("id"), req.MediaID, true); err != nil {
		return nil, err
	}
	return web.NoContent(), nil
}

func (a *API) setPlaylistItem(r *web.Request) (*web.Response, error) {
	if _, err := a.ownedPlaylist(r, true); err != nil {
		return nil, err
	}
	var req struct {
		Present *bool `json:"present"`
	}
	if err := validatedBody(r, &req, rule.Field(&req.Present, rule.Required.Message("Choose whether this item belongs in the playlist"))); err != nil {
		return nil, err
	}
	mediaID := r.PathValue("mediaId")
	if *req.Present {
		if err := a.ensureMedia(r, mediaID); err != nil {
			return nil, err
		}
	}
	if _, err := a.db.SetPlaylistMembership(r, viewer(r), r.PathValue("id"), mediaID, *req.Present); err != nil {
		return nil, err
	}
	return web.NoContent(), nil
}

func (a *API) movePlaylistItem(r *web.Request) (*web.Response, error) {
	if _, err := a.ownedPlaylist(r, true); err != nil {
		return nil, err
	}
	var req struct {
		Direction string `json:"direction"`
	}
	const message = "Choose up or down"
	if err := validatedBody(r, &req, rule.Field(&req.Direction, rule.Required.Message(message), rule.In("up", "down").Message(message))); err != nil {
		return nil, err
	}
	if err := a.library.MovePlaylistItem(r, viewer(r), r.PathValue("id"), r.PathValue("mediaId"), req.Direction); err != nil {
		return nil, err
	}
	return web.NoContent(), nil
}

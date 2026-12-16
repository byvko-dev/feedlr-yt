package webapi

import (
	"context"
	"errors"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/cufee/feedlr-yt/internal/api/sponsorblock"
	"github.com/cufee/feedlr-yt/internal/database"
	"github.com/cufee/feedlr-yt/internal/logic"
	"github.com/google/uuid"
	"go.laravel.com/validation"
	"go.laravel.com/validation/rule"
	"go.laravel.com/web"
)

func (a *API) settings(r *web.Request) (*web.Response, error) {
	userID := viewer(r)
	p, err := logic.GetUserSettings(r, a.db, userID)
	if err != nil {
		return nil, err
	}
	settings := Settings{
		SponsorBlock: SegmentSettings{
			Enabled:             p.SponsorBlock.SponsorBlockEnabled,
			Categories:          append([]string{}, p.SponsorBlock.SelectedSponsorBlockCategories...),
			AvailableCategories: categoryDTOs(sponsorblock.AvailableCategories),
		},
		PodcastSegments: SegmentSettings{
			Enabled:             p.PodcastSegments.Enabled,
			Categories:          append([]string{}, p.PodcastSegments.SelectedCategories...),
			AvailableCategories: categoryDTOs(sponsorblock.PodcastAvailableCategories),
		},
		Passkeys: []Passkey{},
		Volume:   p.PlayerVolume,
	}
	if a.sync != nil {
		s, err := a.sync.Status(r, userID)
		if err != nil {
			return nil, err
		}
		settings.YouTubeSync = YouTubeStatus{
			Available: s.Available, Connected: s.Connected, Enabled: s.Enabled,
			PlaylistID: s.PlaylistID, LastError: s.LastError, LastSyncedAt: stamp(s.LastSyncedAt),
		}
	}
	if a.tv != nil {
		s, err := a.tv.Status(r, userID)
		if err != nil {
			return nil, err
		}
		settings.TVSync = TVStatus{
			Available: s.Available, Connected: s.Connected, Enabled: s.Enabled,
			ConnectionState: s.ConnectionState, StateReason: s.StateReason, ScreenName: s.ScreenName,
			LastError: s.LastError, LastConnectedAt: stamp(s.LastConnectedAt), LastEventAt: stamp(s.LastEventAt),
			LastDisconnectAt: stamp(s.LastDisconnectAt), LastUserActivityAt: stamp(s.LastUserActivityAt),
		}
	}
	keys, err := a.db.GetUserPasskeys(r, userID)
	if err != nil {
		return nil, err
	}
	for _, k := range keys {
		settings.Passkeys = append(settings.Passkeys, Passkey{ID: k.ID, Label: k.Label, CreatedAt: stamp(k.CreatedAt)})
	}
	return web.JSON(settings), nil
}

type segmentPatch struct {
	Enabled    *bool     `json:"enabled"`
	Categories *[]string `json:"categories"`
}

func (p *segmentPatch) checkCategories(ctx context.Context, valid []string, field string) error {
	if p.Categories == nil || len(*p.Categories) == 0 {
		return nil
	}
	failures, err := validation.Validate(ctx, p, rule.Field(&p.Categories, rule.In(valid...)))
	if err != nil {
		return err
	}
	if len(failures) > 0 {
		return invalid(field, "Choose available segment categories")
	}
	unique := []string{}
	for _, v := range *p.Categories {
		if !slices.Contains(unique, v) {
			unique = append(unique, v)
		}
	}
	*p.Categories = unique
	return nil
}

func (a *API) patchSettings(r *web.Request) (*web.Response, error) {
	var req struct {
		SponsorBlock    *segmentPatch `json:"sponsorBlock"`
		PodcastSegments *segmentPatch `json:"podcastSegments"`
	}
	if err := body(r, &req); err != nil {
		return nil, err
	}
	patch := database.SettingsPatch{}
	if req.SponsorBlock != nil {
		if err := req.SponsorBlock.checkCategories(r, sponsorblock.ValidCategoryValues, "sponsorBlock.categories"); err != nil {
			return nil, err
		}
		patch.SponsorEnabled = req.SponsorBlock.Enabled
		patch.SponsorCategories = req.SponsorBlock.Categories
	}
	if req.PodcastSegments != nil {
		if err := req.PodcastSegments.checkCategories(r, sponsorblock.ValidPodcastCategoryValues, "podcastSegments.categories"); err != nil {
			return nil, err
		}
		patch.PodcastEnabled = req.PodcastSegments.Enabled
		patch.PodcastCategories = req.PodcastSegments.Categories
	}
	if patch.SponsorEnabled == nil && patch.SponsorCategories == nil && patch.PodcastEnabled == nil && patch.PodcastCategories == nil {
		return nil, invalid("settings", "Submit a preference change")
	}
	userID := viewer(r)
	if _, err := logic.GetUserSettings(r, a.db, userID); err != nil {
		return nil, err
	}
	if err := a.db.PatchUserSettings(r, userID, patch); err != nil {
		return nil, err
	}
	return web.NoContent(), nil
}

func (a *API) disconnectYouTube(r *web.Request) (*web.Response, error) {
	if a.sync == nil {
		return nil, fail(503, "youtube_sync_unavailable", "YouTube synchronization is not configured")
	}
	if err := a.sync.Disconnect(r, viewer(r)); err != nil {
		return nil, err
	}
	return web.NoContent(), nil
}

func (a *API) connectYouTube(r *web.Request) (*web.Response, error) {
	if a.sync == nil {
		return nil, fail(503, "youtube_sync_unavailable", "YouTube synchronization is not configured")
	}
	state := uuid.NewString()
	redirectURL := a.sync.OAuthAuthURL(state + ":" + viewer(r))
	return web.JSON(map[string]string{"redirectUrl": redirectURL}).WithCookie(&http.Cookie{
		Name: "youtube_sync_state", Value: state, Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode,
		Secure: !strings.Contains(os.Getenv("COOKIE_DOMAIN"), "localhost"), Expires: time.Now().Add(10 * time.Minute),
	}), nil
}

func enabledBody(r *web.Request) (bool, error) {
	var req struct {
		Enabled *bool `json:"enabled"`
	}
	if err := validatedBody(r, &req, rule.Field(&req.Enabled, rule.Required.Message("Choose whether synchronization is enabled"))); err != nil {
		return false, err
	}
	return *req.Enabled, nil
}

func (a *API) enableYouTube(r *web.Request) (*web.Response, error) {
	enabled, err := enabledBody(r)
	if err != nil {
		return nil, err
	}
	if a.sync == nil {
		return nil, fail(503, "youtube_sync_unavailable", "YouTube synchronization is not configured")
	}
	if err := a.sync.SetEnabled(r, viewer(r), enabled); err != nil {
		return nil, err
	}
	return web.NoContent(), nil
}

func (a *API) connectTV(r *web.Request) (*web.Response, error) {
	var req struct {
		Code string `json:"code"`
	}
	if err := body(r, &req); err != nil {
		return nil, err
	}
	code := strings.TrimSpace(req.Code)
	if len(code) < 3 || len(code) > 100 {
		return nil, invalid("code", "Enter the pairing code shown on your TV")
	}
	if a.tv == nil {
		return nil, fail(503, "tv_sync_unavailable", "TV synchronization is not configured")
	}
	if err := a.tv.PairWithCode(r, viewer(r), code); err != nil {
		return nil, fail(502, "pairing_failed", "This TV could not be paired. Check the code and try again.")
	}
	return web.NoContent(), nil
}

func (a *API) disconnectTV(r *web.Request) (*web.Response, error) {
	if a.tv == nil {
		return nil, fail(503, "tv_sync_unavailable", "TV synchronization is not configured")
	}
	if err := a.tv.Disconnect(r, viewer(r)); err != nil {
		return nil, err
	}
	return web.NoContent(), nil
}

func (a *API) enableTV(r *web.Request) (*web.Response, error) {
	enabled, err := enabledBody(r)
	if err != nil {
		return nil, err
	}
	if a.tv == nil {
		return nil, fail(503, "tv_sync_unavailable", "TV synchronization is not configured")
	}
	if err := a.tv.SetEnabled(r, viewer(r), enabled); err != nil {
		return nil, err
	}
	return web.NoContent(), nil
}

func (a *API) deletePasskey(r *web.Request) (*web.Response, error) {
	writer, ok := a.db.(interface {
		DeleteUserPasskeyKeepingOne(context.Context, string, string) error
	})
	if !ok {
		return nil, fail(503, "passkeys_unavailable", "Passkey storage is unavailable")
	}
	if err := writer.DeleteUserPasskeyKeepingOne(r, viewer(r), r.PathValue("id")); err != nil {
		if errors.Is(err, database.ErrLastPasskey) {
			return nil, fail(409, "last_passkey", "Keep at least one passkey so you can sign in again")
		}
		return nil, err
	}
	return web.NoContent(), nil
}

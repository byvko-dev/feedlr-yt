package webapi

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/cufee/feedlr-yt/internal/database"
	"github.com/cufee/feedlr-yt/internal/logic"
	"github.com/cufee/feedlr-yt/internal/types"
	"go.laravel.com/validation/rule"
	"go.laravel.com/web"
)

func (a *API) tvPlayerStatus(r *web.Request) (*web.Response, error) {
	if a.tv == nil {
		return web.JSON(logic.TVPlayerStatus{}), nil
	}
	ctx, cancel := context.WithTimeout(r, 2*time.Second)
	defer cancel()
	status, err := a.tv.PlayerStatus(ctx, viewer(r))
	if err != nil {
		return nil, fail(503, "tv_unavailable", "Could not check TV availability")
	}
	return web.JSON(status), nil
}

func (a *API) sendToTV(r *web.Request) (*web.Response, error) {
	var request struct {
		Position *float64 `json:"position"`
	}
	const message = "Choose a valid playback position"
	if err := validatedBody(r, &request, rule.Field(&request.Position, rule.Required.Message(message), rule.Min(0).Message(message))); err != nil {
		return nil, err
	}
	if a.tv == nil {
		return nil, fail(409, "tv_offline", "Your TV is offline")
	}
	if err := a.tv.SendVideo(r, viewer(r), r.PathValue("id"), *request.Position); err != nil {
		a.library.Metrics.IncUserAction("send_video_to_tv", "error")
		switch {
		case errors.Is(err, logic.ErrTVOffline):
			return nil, fail(409, "tv_offline", "Your TV is offline")
		case errors.Is(err, logic.ErrInvalidTVVideo):
			return nil, invalid("mediaId", "Choose a playable YouTube video and position")
		default:
			return nil, fail(502, "tv_send_failed", "Could not send the video to your TV. Please try again.")
		}
	}
	a.library.Metrics.IncUserAction("send_video_to_tv", "success")
	return web.NoContent(), nil
}

type segmentAnalysisReply struct {
	types.PodcastSegmentAnalysisProps
	PollAfterMS int `json:"poll_after_ms,omitzero"`
}

func (a *API) podcastSegments(r *web.Request) (*web.Response, error) {
	return a.segmentAnalysis(r, false)
}

func (a *API) startPodcastSegments(r *web.Request) (*web.Response, error) {
	return a.segmentAnalysis(r, true)
}

func (a *API) segmentAnalysis(r *web.Request, start bool) (*web.Response, error) {
	settings, err := logic.GetUserSettings(r, a.db, viewer(r))
	if err != nil {
		return nil, err
	}
	response := segmentAnalysisReply{PodcastSegmentAnalysisProps: types.PodcastSegmentAnalysisProps{
		Enabled: settings.PodcastSegments.Enabled, Status: "disabled", Segments: []types.PodcastSegmentProps{},
	}}
	if !settings.PodcastSegments.Enabled {
		if start {
			return nil, fail(403, "skipping_disabled", "Enable smart skipping in your podcast settings first")
		}
		return web.JSON(response), nil
	}
	var status logic.PodcastSegmentStatus
	if start {
		status, err = a.library.EnsurePodcastSegmentAnalysis(r, r.PathValue("id"))
	} else {
		status, err = a.library.GetPodcastSegmentStatus(r, r.PathValue("id"))
	}
	if err != nil {
		if database.IsErrNotFound(err) {
			return nil, fail(404, "not_found", "This episode is unavailable")
		}
		return nil, fail(400, "analysis_unavailable", "Could not load segment analysis for this episode")
	}
	response.Status, response.Phase, response.Error = status.Status, status.Phase, status.Error
	response.Source, response.TranscriptReady, response.DurationMS = status.Source, status.TranscriptReady, status.DurationMS
	if status.Status == database.PodcastSegmentPending || status.Status == database.PodcastSegmentRunning {
		response.PollAfterMS = 2000
	}
	type identity struct {
		category, brand string
		start, end      int
	}
	seen := map[identity]bool{}
	for _, segment := range status.Segments {
		if !slices.Contains(settings.PodcastSegments.SelectedCategories, segment.Category) {
			continue
		}
		key := identity{segment.Category, segment.Brand, segment.StartMS, segment.EndMS}
		if seen[key] {
			continue
		}
		seen[key] = true
		response.Segments = append(response.Segments, types.PodcastSegmentProps{
			Category: segment.Category, StartMS: segment.StartMS, EndMS: segment.EndMS,
			StartText: segment.StartText, EndText: segment.EndText, Brand: segment.Brand,
			Reason: segment.Reason, Skippable: true,
		})
	}
	response.HasSegments = len(response.Segments) > 0
	return web.JSON(response), nil
}

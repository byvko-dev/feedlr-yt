package youtube

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/cufee/feedlr-yt/internal/api/youtube/core"
	"github.com/sethvargo/go-retry"
)

var ErrLoginRequired = errors.New("login required")
var errUnavailable = errors.New("youtube video unavailable")

type VideoType string

const (
	VideoTypeUpcomingStream  VideoType = "upcoming_stream"
	VideoTypeLiveStream      VideoType = "live_stream"
	VideoTypeStreamRecording VideoType = "stream_recording"
	VideoTypeVideo           VideoType = "video"
	VideoTypeShort           VideoType = "short"
	VideoTypePrivate         VideoType = "private"
	VideoTypeFailed          VideoType = "failed"
	VideoTypePodcastEpisode  VideoType = "podcast_episode"
)

type VideoDetails struct {
	Video
	ChannelID         string `json:"channelId"`
	ChannelTitle      string `json:"channelTitle"`
	Duration          int    `json:"duration"`
	PublishedDateOnly bool   `json:"-"`
}

// Pace starts, not in-flight requests. The per-client gate is idle when there
// is no traffic, and canceling a waiter doesn't reserve a future slot.
func (c *Client) waitForPlayer(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case c.playerGate <- struct{}{}:
	}
	defer func() { <-c.playerGate }()
	if delay := time.Until(c.nextPlayerRequest); delay > 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	c.nextPlayerRequest = time.Now().Add(time.Second / 25)
	return nil
}

func (c *Client) video(ctx context.Context, id string) (core.Video, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var video core.Video
	b := retry.WithMaxRetries(3, retry.NewConstant(500*time.Millisecond))
	err := retry.Do(ctx, b, func(ctx context.Context) error {
		if err := c.waitForPlayer(ctx); err != nil {
			return err
		}
		var err error
		video, err = c.metadata.Video(ctx, id)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var failure *core.Error
		if errors.As(err, &failure) && (failure.Code == "network" || (failure.Status != nil && *failure.Status >= 500)) {
			return retry.RetryableError(err)
		}
		return err
	})
	if err != nil {
		return core.Video{}, err
	}
	if video.ID != id || video.Authenticated {
		return core.Video{}, errors.New("unexpected youtube metadata response")
	}
	// The core returns a successful envelope even when YouTube refuses a video.
	// Preserve explicit private state for refreshes, never its restricted details.
	if video.IsPrivate {
		return core.Video{ID: id, IsPrivate: true}, nil
	}
	switch video.Availability.Status {
	case "OK", "UNPLAYABLE":
	case "LIVE_STREAM_OFFLINE":
		if !video.IsUpcoming && !video.IsLive && !video.IsLiveContent && video.ContentKind.Kind != "stream" {
			return core.Video{}, errUnavailable
		}
	case "LOGIN_REQUIRED":
		// A bot check can clear on a later refresh. Age restrictions cannot.
		for _, message := range append([]string{video.Availability.Reason}, video.Availability.Messages...) {
			if strings.Contains(strings.ToLower(message), "not a bot") {
				c.recorder.ObserveYouTubeAPICall("player", "bot_detection", ErrLoginRequired)
				return core.Video{}, ErrLoginRequired
			}
		}
	default:
		return core.Video{}, errUnavailable
	}
	return video, nil
}

// GetVideoPlayerDetailsContext fetches player metadata without using Data API v3.
func (c *Client) GetVideoPlayerDetailsContext(ctx context.Context, id string) (details *VideoDetails, err error) {
	defer func() { c.recorder.ObserveYouTubeAPICall("player", "get_video_player_details", err) }()
	v, err := c.video(ctx, id)
	if err != nil {
		return nil, err
	}
	if v.IsPrivate {
		return &VideoDetails{Video: Video{ID: id, Type: VideoTypePrivate}}, nil
	}
	restricted := v.Availability.Status == "UNPLAYABLE" || v.Availability.Status == "LOGIN_REQUIRED"
	if strings.TrimSpace(v.Title) == "" || !channelIDPattern.MatchString(v.ChannelID) {
		if restricted {
			return nil, errUnavailable
		}
		return nil, errors.New("incomplete youtube video metadata")
	}
	kind := VideoTypeVideo
	switch {
	case restricted:
		// Keep public identity for playlists and history, not channel uploads.
		kind = VideoTypeFailed
	case v.IsLive:
		kind = VideoTypeLiveStream
	case v.IsUpcoming:
		kind = VideoTypeUpcomingStream
	case v.IsLiveContent || v.ContentKind.Kind == "stream":
		kind = VideoTypeStreamRecording
	case v.ContentKind.Kind == "short":
		kind = VideoTypeShort
	}
	var published time.Time
	if v.PublishedAt != nil {
		published = time.Unix(*v.PublishedAt, 0).UTC()
	} else if v.PublishedDate != "" {
		published, _ = time.Parse(time.DateOnly, v.PublishedDate)
	}
	// Feedlr uses zero for an unknown duration. Never use it to infer a kind.
	var duration int
	if v.DurationSeconds != nil {
		duration = int(*v.DurationSeconds)
	}
	return &VideoDetails{
		ChannelID: v.ChannelID, ChannelTitle: v.ChannelTitle, Duration: duration,
		PublishedDateOnly: v.PublishedAt == nil && !published.IsZero(),
		Video: Video{
			ID: id, Type: kind, Title: v.Title, Description: v.Description,
			PublishedAt: published, Duration: duration,
			Thumbnail: "https://i.ytimg.com/vi/" + id + "/hqdefault.jpg",
			URL:       "https://www.youtube.com/embed/" + id,
		},
	}, nil
}

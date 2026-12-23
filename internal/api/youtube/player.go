package youtube

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/cufee/feedlr-yt/internal/api/youtube/core"
)

var ErrLoginRequired = errors.New("login required")
var ErrUnavailable = errors.New("youtube video unavailable")
var errIncompleteVideo = errors.New("incomplete youtube video metadata")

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
	ChannelID    string `json:"channelId"`
	ChannelTitle string `json:"channelTitle"`
	Duration     int    `json:"duration"`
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
	return retryMetadata(ctx, 3, func(ctx context.Context) (core.Video, error) {
		return c.fetchVideo(ctx, id)
	})
}

func (c *Client) fetchVideo(ctx context.Context, id string, parts ...string) (core.Video, error) {
	if err := c.waitForPlayer(ctx); err != nil {
		return core.Video{}, err
	}
	video, err := c.metadata.Video(ctx, id, parts...)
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
	if video.Availability.Status == "LOGIN_REQUIRED" {
		// A bot check can clear on a later refresh. Age restrictions cannot.
		for _, message := range append([]string{video.Availability.Reason}, video.Availability.Messages...) {
			if strings.Contains(strings.ToLower(message), "not a bot") {
				c.recorder.ObserveYouTubeAPICall("player", "bot_detection", ErrLoginRequired)
				return core.Video{}, ErrLoginRequired
			}
		}
	}
	return video, nil
}

// GetVideoPlayerDetailsContext fetches player metadata without using Data API v3.
func (c *Client) GetVideoPlayerDetailsContext(ctx context.Context, id string) (details *VideoDetails, err error) {
	defer func() { c.recorder.ObserveYouTubeAPICall("player", "get_video_player_details", err) }()
	return videoDetails(c.video(ctx, id))
}

// GetVideoForImport can still open a video on a cached channel when the watch
// page fails. Ask only for the player, never for an unproxied watch page.
func (c *Client) GetVideoForImport(ctx context.Context, id string) (*VideoDetails, error) {
	details, err := c.GetVideoPlayerDetailsContext(ctx, id)
	if err == nil || ctx.Err() != nil {
		return details, err
	}
	var failure *core.Error
	outage := errors.Is(err, context.DeadlineExceeded)
	if errors.As(err, &failure) {
		outage = failure.Code == "network"
		if failure.Status != nil {
			status := *failure.Status
			outage = status == 403 || status == 407 || status == 429 || status >= 500
		}
	}
	if !outage {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	return videoDetails(c.fetchVideo(ctx, id, "player"))
}

func videoDetails(v core.Video, err error) (*VideoDetails, error) {
	if err != nil {
		return nil, err
	}
	id := v.ID
	if v.IsPrivate {
		return &VideoDetails{Video: Video{ID: id, Type: VideoTypePrivate}}, nil
	}
	stream := v.IsLiveContent || v.ContentKind.Kind == "stream"
	offline := v.Availability.Status == "LIVE_STREAM_OFFLINE" && (v.IsUpcoming || v.IsLive || stream)
	restricted := v.Availability.Status != "OK" && !offline
	if strings.TrimSpace(v.Title) == "" || !channelIDPattern.MatchString(v.ChannelID) {
		if restricted {
			return nil, ErrUnavailable
		}
		return nil, errIncompleteVideo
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
	case stream:
		kind = VideoTypeStreamRecording
	case v.ContentKind.Kind == "short":
		kind = VideoTypeShort
	case v.ContentKind.Kind == "", v.ContentKind.Kind == "unknown", v.ContentKind.Source == "page_metadata":
		// A dated watch page alone also labels Shorts as videos. Recheck before publishing.
		kind = VideoTypeFailed
	}
	// A date without a time must not replace or preempt the channel's exact timestamp.
	var published time.Time
	if v.PublishedAt != nil {
		published = time.Unix(*v.PublishedAt, 0).UTC()
	}
	// Feedlr uses zero for an unknown duration. Never use it to infer a kind.
	var duration int
	if v.DurationSeconds != nil {
		duration = int(*v.DurationSeconds)
	}
	return &VideoDetails{
		ChannelID: v.ChannelID, ChannelTitle: v.ChannelTitle, Duration: duration,
		Video: Video{
			ID: id, Type: kind, Title: v.Title, Description: v.Description,
			PublishedAt: published, Duration: duration,
			Thumbnail: "https://i.ytimg.com/vi/" + id + "/hqdefault.jpg",
			URL:       "https://www.youtube.com/embed/" + id,
		},
	}, nil
}

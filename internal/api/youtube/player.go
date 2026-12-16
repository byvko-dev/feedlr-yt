package youtube

import (
	"context"
	"errors"
	"time"

	"github.com/sethvargo/go-retry"
)

var ErrLoginRequired = errors.New("login required")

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

type Microformat struct {
	PlayerMicroformatRenderer PlayerMicroformatRenderer `json:"playerMicroformatRenderer"`
}
type PlayerMicroformatRenderer struct {
	LengthSeconds     string `json:"lengthSeconds"`
	ExternalChannelID string `json:"externalChannelId"`
	PublishDate       string `json:"publishDate"`
	OwnerChannelName  string `json:"ownerChannelName"`
}
type StreamingData struct {
	Formats         []playerFormat `json:"formats"`
	AdaptiveFormats []playerFormat `json:"adaptiveFormats"`
}

type playerFormat struct {
	Width            int    `json:"width"`
	Height           int    `json:"height"`
	ApproxDurationMs string `json:"approxDurationMs"`
}

type Thumbnail struct {
	Thumbnails []struct {
		URL string `json:"url"`
	} `json:"thumbnails"`
}
type PlayerVideoDetails struct {
	Title            string `json:"title"`
	LengthSeconds    string `json:"lengthSeconds"`
	ChannelID        string `json:"channelId"`
	ShortDescription string `json:"shortDescription"`
	Author           string `json:"author"`
	IsPrivate        bool   `json:"isPrivate"`
	IsLive           bool   `json:"isLive"`
	IsLiveContent    bool   `json:"isLiveContent"`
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

// GetVideoPlayerDetailsContext fetches player metadata without using Data API v3.
func (c *Client) GetVideoPlayerDetailsContext(ctx context.Context, videoId string) (*VideoDetails, error) {
	var result *VideoDetails
	b := retry.WithMaxRetries(3, retry.NewConstant(500*time.Millisecond))
	err := retry.Do(ctx, b, func(ctx context.Context) error {
		if err := c.waitForPlayer(ctx); err != nil {
			return err
		}
		details, err := c.getDesktopPlayerDetailsContext(ctx, videoId)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			if errors.Is(err, ErrLoginRequired) {
				c.recorder.ObserveYouTubeAPICall("player", "bot_detection", err)
			}
			return retry.RetryableError(err)
		}
		result = details
		return nil
	})
	c.recorder.ObserveYouTubeAPICall("player", "get_video_player_details", err)
	return result, err
}

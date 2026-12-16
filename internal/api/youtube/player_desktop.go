package youtube

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/pkg/errors"
	"github.com/rs/zerolog/log"
)

type DesktopPlayerResponse struct {
	StreamingData      StreamingData            `json:"streamingData"`
	PlayabilityStatus  DesktopPlayabilityStatus `json:"playabilityStatus"`
	PlayerVideoDetails PlayerVideoDetails       `json:"videoDetails"`
	Microformat        Microformat              `json:"microformat"`
}

type DesktopPlayabilityStatus struct {
	Status   string   `json:"status"`
	Reason   string   `json:"reason"`
	Messages []string `json:"messages"`
}

func (s DesktopPlayabilityStatus) inferPrivate() bool {
	for _, message := range s.Messages {
		if strings.Contains(message, "private video") {
			return true
		}
	}
	return false
}

func (s DesktopPlayabilityStatus) inferLoginRequiredError() bool {
	if s.Status != "LOGIN_REQUIRED" {
		return false
	}

	checks := append([]string{s.Reason}, s.Messages...)
	for _, check := range checks {
		normalized := strings.ToLower(strings.TrimSpace(check))
		normalized = strings.ReplaceAll(normalized, "’", "'")
		normalized = strings.ReplaceAll(normalized, "‘", "'")

		if strings.Contains(normalized, "confirm you're not a bot") ||
			strings.Contains(normalized, "confirm you are not a bot") {
			return true
		}
	}

	return false
}

// YouTube serves Shorts directly and redirects regular videos to the watch page.
func (c *Client) isShortsURLContext(ctx context.Context, videoID string, userAgent string) bool {
	httpClient := c.httpClientWithTimeout(5 * time.Second)
	httpClient.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	}

	shortsURL := "https://www.youtube.com/shorts/" + videoID

	status, err := probeShortsURLContext(ctx, httpClient, http.MethodHead, shortsURL, userAgent)
	c.recorder.ObserveYouTubeAPICall("player", "shorts_head_probe", err)
	if err == nil && status == http.StatusOK {
		return true
	}
	if ctx.Err() != nil || (err == nil && status == http.StatusSeeOther) {
		return false
	}

	// Some proxies mishandle HEAD requests. Fall back to a lightweight GET probe.
	status, err = probeShortsURLContext(ctx, httpClient, http.MethodGet, shortsURL, userAgent)
	c.recorder.ObserveYouTubeAPICall("player", "shorts_get_probe", err)
	return err == nil && status == http.StatusOK
}

func probeShortsURLContext(ctx context.Context, client *http.Client, method, shortsURL, userAgent string) (int, error) {
	req, err := http.NewRequestWithContext(ctx, method, shortsURL, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Referer", "https://www.youtube.com/")
	if method == http.MethodGet {
		req.Header.Set("Range", "bytes=0-0")
	}

	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	return resp.StatusCode, nil
}

const playerURL = "https://www.youtube.com/youtubei/v1/player"

func (c *Client) getDesktopPlayerDetailsContext(ctx context.Context, videoId string) (*VideoDetails, error) {
	token, err := c.auth.Token(ctx)
	c.recorder.ObserveYouTubeAPICall("player", "resolve_auth_token", err)
	if err != nil {
		return nil, err
	}

	bodyContext, err := c.auth.GetContext(ctx)
	c.recorder.ObserveYouTubeAPICall("player", "resolve_player_context", err)
	if err != nil {
		return nil, err
	}

	body, err := bodyContext.ForVideo(token, videoId)
	c.recorder.ObserveYouTubeAPICall("player", "build_player_payload", err)
	if err != nil {
		return nil, err
	}

	client := c.httpClientWithTimeout(10 * time.Second)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, playerURL, body)
	c.recorder.ObserveYouTubeAPICall("player", "build_player_request", err)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	bodyContext.SetHeaders(req)

	res, err := client.Do(req)
	c.recorder.ObserveYouTubeAPICall("player", "player_request", err)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()

	responseBody, err := io.ReadAll(io.LimitReader(res.Body, 16<<20))
	c.recorder.ObserveYouTubeAPICall("player", "player_response_body", err)
	if err != nil {
		return nil, err
	}
	if res.StatusCode != 200 {
		c.recorder.ObserveYouTubeAPICall("player", "player_status", errors.New("non_200_status"))
		return nil, errors.Errorf("player returned HTTP %d", res.StatusCode)
	}
	c.recorder.ObserveYouTubeAPICall("player", "player_status", nil)

	var details DesktopPlayerResponse
	err = json.Unmarshal(responseBody, &details)
	c.recorder.ObserveYouTubeAPICall("player", "parse_player_response", err)
	if err != nil {
		return nil, errors.Wrap(err, "failed to parse response body")
	}
	return c.videoDetails(ctx, videoId, bodyContext.UserAgent, details)
}

func (c *Client) videoDetails(ctx context.Context, videoId, userAgent string, details DesktopPlayerResponse) (*VideoDetails, error) {
	// Get duration from primary source, fallback to microformat
	duration, _ := strconv.Atoi(details.PlayerVideoDetails.LengthSeconds)
	if duration == 0 {
		duration, _ = strconv.Atoi(details.Microformat.PlayerMicroformatRenderer.LengthSeconds)
	}
	// Get channel ID from primary source, fallback to microformat
	channelID := details.PlayerVideoDetails.ChannelID
	if channelID == "" {
		channelID = details.Microformat.PlayerMicroformatRenderer.ExternalChannelID
	}
	channelTitle := details.PlayerVideoDetails.Author
	if channelTitle == "" {
		channelTitle = details.Microformat.PlayerMicroformatRenderer.OwnerChannelName
	}
	fullDetails := VideoDetails{
		ChannelTitle: channelTitle,
		ChannelID:    channelID,
		Duration:     duration,
		Video: Video{
			Type:        VideoTypeVideo,
			ID:          videoId,
			Title:       details.PlayerVideoDetails.Title,
			Duration:    duration,
			Description: details.PlayerVideoDetails.ShortDescription,
			Thumbnail:   "https://i.ytimg.com/vi/" + videoId + "/hqdefault.jpg",
			URL:         "https://www.youtube.com/embed/" + videoId,
		},
	}
	if details.Microformat.PlayerMicroformatRenderer.PublishDate != "" {
		fullDetails.Video.PublishedAt, _ = time.Parse(time.RFC3339, details.Microformat.PlayerMicroformatRenderer.PublishDate)
	}

	// Check if a video is live content (stream)
	if details.PlayerVideoDetails.IsLiveContent {
		if details.PlayerVideoDetails.IsLive {
			// Currently live
			fullDetails.Type = VideoTypeLiveStream
			return &fullDetails, nil
		} else if duration == 0 {
			// Not live yet, no duration = upcoming
			fullDetails.Type = VideoTypeUpcomingStream
			return &fullDetails, nil
		} else {
			// Has duration, not live = past stream recording
			fullDetails.Type = VideoTypeStreamRecording
			return &fullDetails, nil
		}
	}

	if details.PlayerVideoDetails.IsPrivate || details.PlayabilityStatus.inferPrivate() {
		fullDetails.Type = VideoTypePrivate
		return &fullDetails, nil
	}

	// Some other issue, not a private video explicitly
	if details.PlayabilityStatus.Status == "LOGIN_REQUIRED" {
		log.Warn().Str("video", videoId).Str("reason", details.PlayabilityStatus.Reason).Strs("messages", details.PlayabilityStatus.Messages).Msg("login required to view content")
		if details.PlayabilityStatus.inferLoginRequiredError() {
			return nil, ErrLoginRequired
		}
		fullDetails.Type = VideoTypeFailed
		return &fullDetails, nil
	}

	// Check if this video is a Short and get duration if needed
	hasStreamingData := len(details.StreamingData.Formats) > 0 || len(details.StreamingData.AdaptiveFormats) > 0
	for _, formats := range [][]playerFormat{details.StreamingData.Formats, details.StreamingData.AdaptiveFormats} {
		for _, format := range formats {
			if fullDetails.Duration == 0 {
				// Ignore sub-second placeholders (e.g. 93ms) and use the first useful duration.
				if ms, err := strconv.Atoi(format.ApproxDurationMs); err == nil && ms >= 1000 {
					fullDetails.Duration = ms / 1000
					fullDetails.Video.Duration = fullDetails.Duration
				}
			}
			if format.Width < format.Height {
				fullDetails.Type = VideoTypeShort
				return &fullDetails, nil
			}
		}
	}

	// Fallback: check if /shorts/{id} URL resolves (200 = short, 303 = not short)
	if fullDetails.Duration > 0 && fullDetails.Duration <= 180 {
		if c.isShortsURLContext(ctx, videoId, userAgent) {
			fullDetails.Type = VideoTypeShort
			return &fullDetails, nil
		}
	}

	// Duration-based Short detection
	// Use stricter threshold (60s) when we have streaming data to verify
	// Use lenient threshold (90s) when streaming data is missing (can't check dimensions)
	shortDurationThreshold := 60
	if !hasStreamingData {
		shortDurationThreshold = 90
	}
	if fullDetails.Duration > 0 && fullDetails.Duration <= shortDurationThreshold {
		fullDetails.Type = VideoTypeShort
	}

	if !hasStreamingData && fullDetails.Duration == 0 {
		log.Warn().Str("video", videoId).Msg("missing streaming data and duration - possible rate limiting")
	}

	return &fullDetails, nil
}

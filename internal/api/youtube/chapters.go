package youtube

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"time"

	"github.com/cufee/feedlr-yt/internal/api/youtube/core"
)

// Chapter times are seconds, matching the media element's playback clock.
type Chapter struct {
	Start      float64            `json:"start"`
	End        float64            `json:"end"`
	Title      string             `json:"title"`
	Thumbnails []ChapterThumbnail `json:"thumbnails,omitempty"`
}

type ChapterThumbnail = core.Thumbnail
type ChapterThumbnailCrop = core.Crop

// VideoTimeline keeps scrub previews independent of chapter navigation.
type VideoTimeline struct {
	Chapters            []Chapter   `json:"chapters"`
	Storyboard          *Storyboard `json:"storyboard,omitempty"`
	ChaptersUnconfirmed bool        `json:"-"`
}

type Storyboard struct {
	Duration float64  `json:"duration"`
	Interval float64  `json:"interval"`
	Count    int      `json:"count"`
	Width    int      `json:"width"`
	Height   int      `json:"height"`
	Columns  int      `json:"columns"`
	Rows     int      `json:"rows"`
	Sheets   []string `json:"sheets"`
}

func (c *Client) GetVideoTimeline(ctx context.Context, videoID string, duration float64) (timeline VideoTimeline, err error) {
	defer func() { c.recorder.ObserveYouTubeAPICall("web", "get_video_chapters", err) }()
	v, err := c.video(ctx, videoID)
	if err != nil {
		return timeline, err
	}
	if v.IsPrivate || v.Availability.Status != "OK" {
		return timeline, ErrUnavailable
	}
	timeline.Chapters = chapters(v.Chapters, duration)
	if v.Storyboard != nil {
		board := Storyboard(*v.Storyboard)
		if board.Duration == 0 {
			board.Duration = duration
		}
		if board.Interval == 0 && board.Duration > 0 && board.Count > 0 {
			board.Interval = board.Duration / float64(board.Count)
		}
		timeline.Storyboard = &board
	}
	if len(timeline.Chapters) == 0 {
		if !slices.Contains(v.Sources, "watch_page") || (v.PublishedAt == nil && v.PublishedDate == "") {
			return timeline, fmt.Errorf("youtube timeline lacks a complete watch page")
		}
		// The WEB player can supply a date even when the page omitted chapters.
		timeline.ChaptersUnconfirmed = slices.Contains(v.Sources, "web_microformat")
	}
	return timeline, nil
}

func ChaptersFromDescription(videoID, description string, duration float64) []Chapter {
	return chapters(core.ParseDescription(videoID, description, duration), duration)
}

func chapters(markers []core.Chapter, duration float64) []Chapter {
	result := make([]Chapter, len(markers))
	for i, marker := range markers {
		result[i] = Chapter(marker)
	}
	// When the player omits duration the core leaves the last chapter open.
	if last := len(result) - 1; last >= 0 && result[last].End <= result[last].Start {
		result[last].End = max(duration, result[last].Start)
	}
	return result
}

// GetChapterThumbnail only accepts YouTube's image host, including redirects.
// Callers obtain the URL from cached timeline metadata rather than request parameters.
func (c *Client) GetChapterThumbnail(ctx context.Context, imageURL string) ([]byte, string, error) {
	allowed := func(raw string) bool {
		parsed, err := url.Parse(raw)
		return err == nil && parsed.Scheme == "https" && parsed.Host == "i.ytimg.com" && parsed.User == nil
	}
	if !allowed(imageURL) {
		return nil, "", fmt.Errorf("invalid chapter thumbnail host")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	client := *c.http
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 3 || !allowed(req.URL.String()) {
			return fmt.Errorf("invalid chapter thumbnail redirect")
		}
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, imageURL, nil)
	if err != nil {
		return nil, "", err
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("thumbnail returned HTTP %d", res.StatusCode)
	}
	const maxBytes = 2 << 20
	body, err := io.ReadAll(io.LimitReader(res.Body, maxBytes+1))
	if err != nil || len(body) > maxBytes {
		return nil, "", fmt.Errorf("thumbnail exceeds size limit or failed to read")
	}
	contentType := http.DetectContentType(body)
	if contentType != "image/jpeg" && contentType != "image/png" && contentType != "image/webp" {
		return nil, "", fmt.Errorf("invalid thumbnail content type")
	}
	return body, contentType, nil
}

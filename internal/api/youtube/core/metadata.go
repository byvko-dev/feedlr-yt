package core

import (
	"context"
	"strconv"
)

// Only fields used by Feedlr are decoded. Metadata formats need not have URLs.
type Video struct {
	ID              string   `json:"id"`
	Title           string   `json:"title"`
	Description     string   `json:"description"`
	ChannelID       string   `json:"channel_id"`
	ChannelTitle    string   `json:"channel_title"`
	DurationSeconds *float64 `json:"duration_seconds"`
	PublishedAt     *int64   `json:"published_at"`
	PublishedDate   string   `json:"published_date"`
	IsPrivate       bool     `json:"is_private"`
	IsLive          bool     `json:"is_live"`
	IsLiveContent   bool     `json:"is_live_content"`
	IsUpcoming      bool     `json:"is_upcoming"`
	Authenticated   bool     `json:"authenticated"`
	Sources         []string `json:"sources"`
	ContentKind     struct {
		Kind   string `json:"kind"`
		Source string `json:"source"`
	} `json:"content_kind"`
	Availability struct {
		Status   string   `json:"status"`
		Reason   string   `json:"reason"`
		Messages []string `json:"messages"`
	} `json:"availability"`
	Chapters   []Chapter   `json:"chapters"`
	Storyboard *Storyboard `json:"storyboard"`
}

type Channel struct {
	ID          string      `json:"id"`
	Title       string      `json:"title"`
	Description string      `json:"description"`
	Thumbnails  []Thumbnail `json:"thumbnails"`
}

type Chapter struct {
	Start      float64     `json:"start_seconds"`
	End        float64     `json:"end_seconds"`
	Title      string      `json:"title"`
	Thumbnails []Thumbnail `json:"thumbnails"`
}

type Thumbnail struct {
	URL    string `json:"url"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
	Sprite *Crop  `json:"sprite,omitempty"`
}

type Crop struct {
	X      int `json:"x"`
	Y      int `json:"y"`
	Width  int `json:"width"`
	Height int `json:"height"`
}

type Storyboard struct {
	Duration float64  `json:"duration_seconds"`
	Interval float64  `json:"interval_seconds"`
	Count    int      `json:"count"`
	Width    int      `json:"width"`
	Height   int      `json:"height"`
	Columns  int      `json:"columns"`
	Rows     int      `json:"rows"`
	Sheets   []string `json:"sheets"`
}

// Only the watch page and channel lookups use the proxy. The core always
// sends the player request inside video directly.
func (c *Client) metadataRequest(kind, id string) map[string]any {
	request := map[string]any{"type": kind, kind + "_id": id}
	if proxy := c.proxies.Next(); proxy != nil {
		request["config"] = map[string]string{"proxy_url": proxy.String()}
	}
	return request
}

func (c *Client) Video(ctx context.Context, id string, parts ...string) (Video, error) {
	request := c.metadataRequest("video", id)
	if len(parts) != 0 {
		request["parts"] = parts
	}
	return call[Video](ctx, c, request)
}

func (c *Client) Channel(ctx context.Context, id string) (Channel, error) {
	return call[Channel](ctx, c, c.metadataRequest("channel", id))
}

// ParseDescription is local only. The server can still return chapters from its
// cached description when a network lookup fails or all slots are occupied.
func ParseDescription(id, description string, duration float64) []Chapter {
	if description == "" {
		return nil
	}
	video, err := invoke[Video](map[string]any{
		"type": "parse_video", "video_id": id,
		"json": map[string]any{"videoDetails": map[string]string{
			"videoId":          id,
			"shortDescription": description,
			"lengthSeconds":    strconv.FormatFloat(duration, 'f', -1, 64),
		}},
	})
	if err != nil {
		return nil
	}
	return video.Chapters
}

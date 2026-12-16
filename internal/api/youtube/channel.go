package youtube

import (
	"context"
	"fmt"
	"strings"
	"time"
)

type Channel struct {
	ID          string
	URL         string
	Title       string
	Thumbnail   string
	Description string
}
type Video struct {
	Type        VideoType
	ID          string
	URL         string
	Title       string
	Duration    int
	Thumbnail   string
	PublishedAt time.Time
	Description string
}

func (v Video) isShort() bool {
	if v.Type == VideoTypeShort {
		return true
	}
	if v.Type != VideoTypeVideo || v.Duration <= 0 {
		return false
	}
	if v.Duration <= 60 {
		return true
	}
	// Shorts can be longer now; use explicit metadata markers to avoid false positives.
	return v.Duration <= 180 && looksLikeShortsMetadata(v.Title, v.Description)
}

func looksLikeShortsMetadata(values ...string) bool {
	for _, value := range values {
		lower := strings.ToLower(value)
		if strings.Contains(lower, "#shorts") || strings.Contains(lower, "#short") || strings.Contains(lower, "/shorts/") {
			return true
		}
	}
	return false
}

func channelURL(id string) string {
	return "https://www.youtube.com/channel/" + id
}

func (c *Client) SearchChannelsContext(ctx context.Context, query string, limit int) ([]Channel, error) {
	if limit < 1 {
		limit = 3
	}
	res, err := c.service.Search.List([]string{"id", "snippet"}).Q(query).Type("channel").MaxResults(int64(limit)).Context(ctx).Do()
	c.recorder.ObserveYouTubeAPICall("data_v3", "search_channels", err)
	if err != nil {
		return nil, fmt.Errorf("search failed: %w", err)
	}

	var channels []Channel
	for _, item := range res.Items {
		if item == nil || item.Id == nil || item.Snippet == nil {
			continue
		}
		var thumbnail string
		if images := item.Snippet.Thumbnails; images != nil && images.Default != nil {
			thumbnail = images.Default.Url
		}
		channels = append(channels, Channel{
			ID:          item.Id.ChannelId,
			Title:       item.Snippet.Title,
			Description: item.Snippet.Description,
			Thumbnail:   thumbnail,
			URL:         channelURL(item.Id.ChannelId),
		})
	}

	return channels, nil
}

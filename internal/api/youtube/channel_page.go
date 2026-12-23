package youtube

import (
	"context"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/cufee/feedlr-yt/internal/api/youtube/core"
)

var channelIDPattern = regexp.MustCompile(`^UC[A-Za-z0-9_-]{22}$`)

// ChannelUploadsPlaylistID derives the canonical uploads playlist for a
// channel. YouTube channel IDs use a UC prefix and their uploads playlists use
// the same suffix with a UU prefix.
func ChannelUploadsPlaylistID(channelID string) (string, error) {
	if !channelIDPattern.MatchString(channelID) {
		return "", fmt.Errorf("invalid YouTube channel ID")
	}
	return "UU" + channelID[2:], nil
}

// GetChannelPage fetches public channel metadata without credentials or Data API quota.
func (c *Client) GetChannelPage(ctx context.Context, channelID string) (channel *Channel, err error) {
	defer func() { c.recorder.ObserveYouTubeAPICall("web", "get_channel_page", err) }()
	if !channelIDPattern.MatchString(channelID) {
		return nil, fmt.Errorf("invalid YouTube channel ID")
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	metadata, err := retryMetadata(ctx, 1, func(ctx context.Context) (core.Channel, error) {
		return c.metadata.Channel(ctx, channelID)
	})
	if err != nil {
		return nil, err
	}
	if metadata.ID != channelID || strings.TrimSpace(metadata.Title) == "" {
		return nil, fmt.Errorf("channel response contains no matching channel metadata")
	}
	channel = &Channel{ID: channelID, URL: channelURL(channelID), Title: metadata.Title, Description: metadata.Description}
	// These URLs become server-side image requests. Never store arbitrary hosts.
	var width int
	for _, image := range metadata.Thumbnails {
		raw := image.URL
		if strings.HasPrefix(raw, "//") {
			raw = "https:" + raw
		}
		u, err := url.Parse(raw)
		if err != nil || u.Scheme != "https" || u.User != nil || image.Width < width {
			continue
		}
		switch u.Host {
		case "yt3.ggpht.com", "yt3.googleusercontent.com", "i.ytimg.com":
			channel.Thumbnail, width = raw, image.Width
		}
	}
	return channel, nil
}

package youtube

import (
	"context"
	"net/http"
	"testing"
	"testing/synctest"

	"github.com/cufee/feedlr-yt/internal/api/youtube/core"
	"github.com/cufee/feedlr-yt/tests/mock"
)

const testPageChannelID = "UCYO_jab_esuFRV4b17AJtAw"

func TestChannelUploadsPlaylistID(t *testing.T) {
	if got, err := ChannelUploadsPlaylistID("UCBR8-60-B28hp2BmDPdntcQ"); err != nil || got != "UUBR8-60-B28hp2BmDPdntcQ" {
		t.Fatalf("uploads playlist: %q, %v", got, err)
	}
	for _, id := range []string{"UUYO_jab_esuFRV4b17AJtAw", "UC123", testPageChannelID + "x", "UCYO/jab/esuFRV4b17AJtAw"} {
		if _, err := ChannelUploadsPlaylistID(id); err == nil {
			t.Errorf("accepted invalid channel %q", id)
		}
	}
}

func TestChannelRetriesTransientFailures(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, failure := range []*core.Error{{Code: "request_failed", Status: new(http.StatusProxyAuthRequired)}, {Code: "invalid_response"}} {
			calls := 0
			c := &Client{metadata: mock.Metadata{GetChannel: func(_ context.Context, id string) (core.Channel, error) {
				calls++
				if calls == 1 {
					return core.Channel{}, failure
				}
				return core.Channel{ID: id, Title: "Channel"}, nil
			}}}
			if _, err := c.GetChannelPage(t.Context(), testPageChannelID); err != nil || calls != 2 {
				t.Fatalf("channel lookup after %v: calls=%d, err=%v", failure, calls, err)
			}
		}
	})
}

func TestGetChannelPageKeepsLargestTrustedAvatar(t *testing.T) {
	response := core.Channel{ID: testPageChannelID, Title: "A & B", Thumbnails: []core.Thumbnail{
		{URL: "//yt3.googleusercontent.com/avatar", Width: 900},
		{URL: "https://yt3.ggpht.com/small", Width: 72},
		{URL: "https://yt3.ggpht.com.example.org/invalid", Width: 1200},
	}}
	c := &Client{metadata: mock.Metadata{GetChannel: func(context.Context, string) (core.Channel, error) { return response, nil }}}
	channel, err := c.GetChannelPage(t.Context(), testPageChannelID)
	if err != nil || channel.Title != response.Title || channel.Thumbnail != "https://yt3.googleusercontent.com/avatar" {
		t.Fatalf("unexpected metadata: %+v, %v", channel, err)
	}
	response.ID = "UC_x5XG1OV2P6uZZ5FSM9Ttw"
	if _, err := c.GetChannelPage(t.Context(), testPageChannelID); err == nil {
		t.Fatal("accepted metadata for a different channel")
	}
}

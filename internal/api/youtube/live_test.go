package youtube

import (
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/cufee/feedlr-yt/internal/api/youtube/core"
	"github.com/cufee/feedlr-yt/internal/netproxy"
)

func TestLiveYouTube(t *testing.T) {
	if os.Getenv("FEEDLR_INTEGRATION_TESTS") != "1" {
		t.Skip("set FEEDLR_INTEGRATION_TESTS=1 to run integration tests against live services")
	}
	if os.Getenv("YOUTUBE_API_KEY") == "" {
		t.Skip("YOUTUBE_API_KEY not set")
	}

	httpClient := &http.Client{Timeout: 15 * time.Second}
	client, err := NewClientWithHTTPClient(os.Getenv("YOUTUBE_API_KEY"), core.NewClient(nil), httpClient, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"UCUyeluBRhGPCW4rPe_UvBZQ", "UCXuqSBlHAE6Xw-yeJA0Tunw"} {
		t.Run(id, func(t *testing.T) {
			playlist, err := ChannelUploadsPlaylistID(id)
			if err != nil {
				t.Fatal(err)
			}
			videos, err := client.GetPlaylistVideosContext(t.Context(), playlist, time.Time{}, 3)
			if err != nil || len(videos) != 3 {
				t.Fatalf("uploads: %d videos, %v", len(videos), err)
			}
		})
	}
}

func TestLiveAnonymousMetadata(t *testing.T) {
	if os.Getenv("FEEDLR_INTEGRATION_TESTS") != "1" {
		t.Skip("set FEEDLR_INTEGRATION_TESTS=1 to run integration tests against live services")
	}
	proxies, err := netproxy.NewProxyPool(os.Getenv("YOUTUBE_PROXY_URLS"), nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &Client{metadata: core.NewClient(proxies), playerGate: make(chan struct{}, 1)}
	for id, want := range map[string]VideoType{
		"EktGMkJeTlM": VideoTypeVideo, "aPqG5OIbiJo": VideoTypeVideo,
		"GODPh96F0M0": VideoTypeStreamRecording, "aARsNGL-Xwc": VideoTypeVideo,
		"KeLmi62DmjU": VideoTypeShort, "H4iECWYllc4": VideoTypeShort, "1GA8AngP758": VideoTypeShort,
	} {
		t.Run(id, func(t *testing.T) {
			details, err := client.GetVideoPlayerDetailsContext(t.Context(), id)
			if err != nil {
				t.Fatal(err)
			}
			if details.Type != want {
				t.Errorf("got %s, want %s", details.Type, want)
			}
			if details.PublishedAt.IsZero() {
				t.Error("missing publication date for a published upload")
			}
		})
	}
}

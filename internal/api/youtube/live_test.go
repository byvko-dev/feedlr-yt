package youtube

import (
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/cufee/feedlr-yt/internal/api/youtube/auth"
	"github.com/cufee/feedlr-yt/tests/mock"
)

func TestLiveYouTube(t *testing.T) {
	if os.Getenv("FEEDLR_INTEGRATION_TESTS") != "1" {
		t.Skip("set FEEDLR_INTEGRATION_TESTS=1 to run integration tests against live services")
	}
	if os.Getenv("YOUTUBE_API_KEY") == "" {
		t.Skip("YOUTUBE_API_KEY not set")
	}

	httpClient := &http.Client{Timeout: 15 * time.Second}
	session, err := auth.NewClientWithHTTPClient(&mock.AuthStore{}, httpClient, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { session.Close() })
	done, err := session.Authenticate(t.Context(), true)
	if err != nil {
		t.Fatal(err)
	}
	<-done
	if session.AuthStatus() != auth.AuthStatusAuthenticated {
		t.Fatal("device authentication failed")
	}
	client, err := NewClientWithHTTPClient(os.Getenv("YOUTUBE_API_KEY"), session, httpClient, nil)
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
	for id, want := range map[string]VideoType{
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
		})
	}
}

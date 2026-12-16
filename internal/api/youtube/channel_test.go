package youtube

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/cufee/feedlr-yt/internal/api/youtube/auth"
	"github.com/cufee/feedlr-yt/tests/mock"
	"google.golang.org/api/option"
	youtubeapi "google.golang.org/api/youtube/v3"
)

func TestGetPlaylistVideosUsesUploadsIDWithoutChannelLookup(t *testing.T) {
	var requestPath string
	var playlistID string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestPath = r.URL.Path
		playlistID = r.URL.Query().Get("playlistId")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"items":[]}`))
	}))
	defer server.Close()

	service, err := youtubeapi.NewService(
		t.Context(),
		option.WithEndpoint(server.URL+"/"),
		option.WithHTTPClient(server.Client()),
		option.WithoutAuthentication(),
	)
	if err != nil {
		t.Fatal(err)
	}
	c := &Client{service: service}
	uploadsID, err := ChannelUploadsPlaylistID(testPageChannelID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.GetPlaylistVideosContext(t.Context(), uploadsID, time.Time{}, 3); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(requestPath, "channels") {
		t.Fatalf("unexpected channel lookup: %s", requestPath)
	}
	if !strings.Contains(requestPath, "playlistItems") {
		t.Fatalf("unexpected API request: %s", requestPath)
	}
	if playlistID != "UUYO_jab_esuFRV4b17AJtAw" {
		t.Fatalf("playlistId=%q", playlistID)
	}
}

func liveClient(t *testing.T) *Client {
	t.Helper()
	if os.Getenv("FEEDLR_INTEGRATION_TESTS") == "" {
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
	return client
}

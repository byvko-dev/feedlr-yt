package youtube

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cufee/feedlr-yt/internal/api/youtube/auth"
	"github.com/cufee/feedlr-yt/internal/database/models"
	"github.com/cufee/feedlr-yt/tests/mock"
)

func TestProviderCredentialsAndContextStayWithClient(t *testing.T) {
	type requestKey struct{}
	for _, name := range []string{"first", "second"} {
		t.Run(name, func(t *testing.T) {
			ctx := context.WithValue(t.Context(), requestKey{}, name)
			store := &mock.AuthStore{}
			if err := store.UpsertConfiguration(ctx, models.AppConfiguration{ID: "youtube-oauth-store", Version: 1, Data: []byte(`{"token":{"Refresh":"refresh"}}`)}); err != nil {
				t.Fatal(err)
			}
			httpClient := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.Context().Value(requestKey{}) != name {
					t.Error("lost caller context")
				}
				if key := req.URL.Query().Get("key"); strings.HasSuffix(req.URL.Path, "/playlistItems") {
					if key != name {
						t.Error("incorrect Data API key")
					}
				} else if key != "" {
					t.Error("Data API credentials leaked to web or player request")
				}
				var body string
				switch req.URL.Path {
				case "/o/oauth2/token":
					body = fmt.Sprintf(`{"access_token":"token-%s","expires_in":3600}`, name)
				case "/youtube/v3/playlistItems":
					body = `{"items":[{}, {"snippet":{"resourceId":{"videoId":"skipped"}}}, {"snippet":{"title":"#shorts","resourceId":{"videoId":"short"}}}, {"snippet":{"title":"Video","resourceId":{"videoId":"expected"}}}]}`
				case "/sw.js_data":
					device := make([]any, 17)
					device[16] = name
					data, _ := json.Marshal([]any{[]any{nil, nil, []any{[]any{device}, "web-key"}}})
					body = ")]}'" + string(data)
				case "/youtubei/v1/player":
					var payload struct {
						VideoID, Continuation string
						Context               struct {
							Client struct{ ClientVersion string }
						}
					}
					if err := json.NewDecoder(req.Body).Decode(&payload); err != nil || payload.VideoID != "expected" || payload.Continuation != "token-"+name || payload.Context.Client.ClientVersion != name {
						t.Errorf("unexpected player request for %q: %v", payload.VideoID, err)
					}
					body = `{"streamingData":{"formats":[{"approxDurationMs":"93"}],"adaptiveFormats":[{"approxDurationMs":"600000"}]}}`
				default:
					return nil, fmt.Errorf("unexpected request: %s", req.URL.Path)
				}
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
			})}
			session, err := auth.NewClientWithHTTPClient(store, httpClient, nil)
			if err != nil {
				t.Fatal(err)
			}
			client, err := NewClientWithHTTPClient(name, session, httpClient, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Parallel()
			done, err := session.Authenticate(ctx, false)
			if err != nil {
				t.Fatal(err)
			}
			<-done
			videos, err := client.GetPlaylistVideosContext(ctx, "uploads", time.Time{}, 3, "skipped")
			if err != nil || len(videos) != 1 || videos[0].ID != "expected" || videos[0].Duration != 600 {
				t.Fatalf("channel videos: %v, %v", videos, err)
			}
		})
	}
}

func TestDataAPIForwardsContextThroughPagination(t *testing.T) {
	type requestKey struct{}
	ctx := context.WithValue(t.Context(), requestKey{}, "import")
	httpClient := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Context().Value(requestKey{}) != "import" {
			t.Errorf("lost caller context on %s", req.URL.Path)
		}
		var body string
		switch req.URL.Path {
		case "/youtube/v3/search":
			body = `{"items":[{"id":{"channelId":"channel"},"snippet":{"title":"Channel"}}]}`
		case "/youtube/v3/playlists":
			body = `{"items":[{"snippet":{"title":"Title","description":"Description"}}]}`
		case "/youtube/v3/playlistItems":
			if req.URL.Query().Get("pageToken") == "next" {
				body = `{"items":[{"snippet":{"resourceId":{"videoId":"b"}}}]}`
			} else {
				body = `{"items":[{"snippet":{"resourceId":{"videoId":"a"}}}],"nextPageToken":"next"}`
			}
		default:
			return nil, fmt.Errorf("unexpected request: %s", req.URL.Path)
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	client, err := NewClientWithHTTPClient("key", &auth.Client{}, httpClient, nil)
	if err != nil {
		t.Fatal(err)
	}
	channels, err := client.SearchChannelsContext(ctx, "channel", 1)
	if err != nil || len(channels) != 1 || channels[0].ID != "channel" {
		t.Fatalf("search returned %v, %v", channels, err)
	}
	title, description, err := client.GetPlaylistMetadataContext(ctx, "playlist")
	if err != nil || title != "Title" || description != "Description" {
		t.Fatalf("metadata returned %q, %q, %v", title, description, err)
	}
	ids, err := client.GetAllPlaylistVideoIDsContext(ctx, "playlist", 2)
	if err != nil || !slices.Equal(ids, []string{"a", "b"}) {
		t.Fatalf("video IDs: %v, %v", ids, err)
	}
}

func TestPlayerPacingIsLocalAndCancelable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, err := NewClientWithHTTPClient("one", &auth.Client{}, &http.Client{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		b, err := NewClientWithHTTPClient("two", &auth.Client{}, &http.Client{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		if a.waitForPlayer(t.Context()) != nil || b.waitForPlayer(t.Context()) != nil || time.Since(start) != 0 {
			t.Fatal("first requests should be independent")
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
		defer cancel()
		if _, err := a.GetVideoPlayerDetailsContext(ctx, "video"); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected deadline, got %v", err)
		}
		if a.waitForPlayer(t.Context()) != nil || time.Since(start) != time.Second/25 {
			t.Fatal("canceled request consumed a player slot")
		}
	})
}

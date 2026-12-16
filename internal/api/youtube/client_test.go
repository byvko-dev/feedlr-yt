package youtube

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

func authenticatedClient(t *testing.T, ctx context.Context, key string, transport mock.Transport) *Client {
	t.Helper()
	store := &mock.AuthStore{}
	if err := store.UpsertConfiguration(ctx, models.AppConfiguration{ID: "youtube-oauth-store", Version: 1, Data: []byte(`{"token":{"Refresh":"refresh"}}`)}); err != nil {
		t.Fatal(err)
	}
	h := &http.Client{Transport: transport}
	session, err := auth.NewClientWithHTTPClient(store, h, nil)
	if err != nil {
		t.Fatal(err)
	}
	client, err := NewClientWithHTTPClient(key, session, h, nil)
	if err != nil {
		t.Fatal(err)
	}
	done, err := session.Authenticate(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	<-done
	return client
}

func webContextResponse(version string) *http.Response {
	device := make([]any, 17)
	device[16] = version
	data, _ := json.Marshal([]any{[]any{nil, nil, []any{[]any{device}, "web-key"}}})
	return mock.Response(200, ")]}'"+string(data))
}

func TestProviderCredentialsAndContextStayWithClient(t *testing.T) {
	type requestKey struct{}
	for _, name := range []string{"first", "second"} {
		t.Run(name, func(t *testing.T) {
			ctx := context.WithValue(t.Context(), requestKey{}, name)
			client := authenticatedClient(t, ctx, name, func(req *http.Request) (*http.Response, error) {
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
					if got := req.URL.Query().Get("playlistId"); got != "UUYO_jab_esuFRV4b17AJtAw" {
						t.Errorf("uploads playlist: %q", got)
					}
					body = `{"items":[null,{}, {"snippet":{}}, {"snippet":{"resourceId":{}}},
						{"snippet":{"resourceId":{"videoId":"skipped"}}},
						{"snippet":{"title":"#Shorts","resourceId":{"videoId":"short"}}},
						{"snippet":{"description":"/shorts/clip","resourceId":{"videoId":"clip"}}},
						{"snippet":{"thumbnails":{"medium":{"width":405,"height":720}},"resourceId":{"videoId":"portrait"}}},
						{"snippet":{"title":"Video","thumbnails":{"medium":{"height":720}},"resourceId":{"videoId":"expected"}}}]}`
				case "/sw.js_data":
					return webContextResponse(name), nil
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
				return mock.Response(200, body), nil
			})
			t.Parallel()
			uploads, err := ChannelUploadsPlaylistID(testPageChannelID)
			if err != nil {
				t.Fatal(err)
			}
			videos, err := client.GetPlaylistVideosContext(ctx, uploads, time.Time{}, 3, "skipped")
			if err != nil || len(videos) != 1 || videos[0].ID != "expected" || videos[0].Duration != 600 {
				t.Fatalf("channel videos: %v, %v", videos, err)
			}
		})
	}
}

func TestDataAPIForwardsContextThroughPagination(t *testing.T) {
	type requestKey struct{}
	ctx := context.WithValue(t.Context(), requestKey{}, "import")
	httpClient := &http.Client{Transport: mock.Transport(func(req *http.Request) (*http.Response, error) {
		if req.Context().Value(requestKey{}) != "import" {
			t.Errorf("lost caller context on %s", req.URL.Path)
		}
		var body string
		switch req.URL.Path {
		case "/youtube/v3/search":
			body = `{"items":[null,{}, {"id":{}}, {"id":{"channelId":"channel"},"snippet":{"title":"Channel","thumbnails":{"default":{"url":"cover"}}}}]}`
		case "/youtube/v3/playlists":
			body = `{"items":[{"snippet":{"title":"Title","description":"Description"}}]}`
		case "/youtube/v3/playlistItems":
			if req.URL.Query().Get("pageToken") == "next" {
				body = `{"items":[{"snippet":{"resourceId":{"videoId":"b"}}},{"snippet":{"resourceId":{"videoId":"extra"}}}]}`
			} else {
				body = `{"items":[null,{}, {"snippet":{}},{"snippet":{"resourceId":{"videoId":"a"}}}],"nextPageToken":"next"}`
			}
		default:
			return nil, fmt.Errorf("unexpected request: %s", req.URL.Path)
		}
		return mock.Response(200, body), nil
	})}
	client, err := NewClientWithHTTPClient("key", &auth.Client{}, httpClient, nil)
	if err != nil {
		t.Fatal(err)
	}
	channels, err := client.SearchChannelsContext(ctx, "channel", 1)
	if err != nil || len(channels) != 1 || channels[0].ID != "channel" || channels[0].Thumbnail != "cover" {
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

func TestPlaylistImportReportsPartialPageFailure(t *testing.T) {
	for name, resp := range map[string]*http.Response{
		"truncated": mock.Response(200, `{"items":[`),
		"quota":     mock.Response(403, `{"error":{"message":"quota exceeded"}}`),
	} {
		t.Run(name, func(t *testing.T) {
			calls := 0
			h := &http.Client{Transport: mock.Transport(func(r *http.Request) (*http.Response, error) {
				calls++
				if calls == 1 {
					return mock.Response(200, `{"items":[{"snippet":{"resourceId":{"videoId":"first"}}}],"nextPageToken":"next"}`), nil
				}
				if r.URL.Query().Get("pageToken") != "next" || calls > 2 {
					t.Fatalf("unexpected page: %s", r.URL)
				}
				return resp, nil
			})}
			c, err := NewClientWithHTTPClient("key", &auth.Client{}, h, nil)
			if err != nil {
				t.Fatal(err)
			}
			if ids, err := c.GetAllPlaylistVideoIDsContext(t.Context(), "playlist", 10); err == nil || !slices.Equal(ids, []string{"first"}) {
				t.Fatalf("partial import: %v, %v", ids, err)
			}
		})
	}
}

func TestPlayerPacingIsLocalAndCancelable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		respond := func(*http.Request) (*http.Response, error) {
			calls++
			return mock.Response(200, `{"videoDetails":{"lengthSeconds":"300"}}`), nil
		}
		a, b := playerClient(t, respond), playerClient(t, respond)
		start := time.Now()
		for _, client := range []*Client{a, b} {
			if _, err := client.GetVideoPlayerDetailsContext(t.Context(), "video"); err != nil || time.Since(start) != 0 {
				t.Fatalf("first request after %v: %v", time.Since(start), err)
			}
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
		defer cancel()
		if _, err := a.GetVideoPlayerDetailsContext(ctx, "video"); !errors.Is(err, context.DeadlineExceeded) || calls != 2 {
			t.Fatalf("expected deadline before dispatch, got %v after %d calls", err, calls)
		}
		if _, err := a.GetVideoPlayerDetailsContext(t.Context(), "video"); err != nil || time.Since(start) != 40*time.Millisecond || calls != 3 {
			t.Fatalf("after cancellation: %v, elapsed=%v, calls=%d", err, time.Since(start), calls)
		}
	})
}

package youtube

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cufee/feedlr-yt/internal/api/youtube/core"
	"github.com/cufee/feedlr-yt/tests/mock"
)

func TestDataAPIForwardsContextThroughPagination(t *testing.T) {
	type requestKey struct{}
	ctx := context.WithValue(t.Context(), requestKey{}, "import")
	httpClient := &http.Client{Transport: mock.Transport(func(req *http.Request) (*http.Response, error) {
		if req.Context().Value(requestKey{}) != "import" || req.URL.Query().Get("key") != "key" {
			t.Errorf("lost caller context or Data API key on %s", req.URL.Path)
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
	client, err := NewClientWithHTTPClient("key", mock.Metadata{}, httpClient, nil)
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
			c, err := NewClientWithHTTPClient("key", mock.Metadata{}, h, nil)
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
		respond := func(_ context.Context, id string) (core.Video, error) {
			calls++
			return publicVideo(id), nil
		}
		a, b := playerClient(t, respond), playerClient(t, respond)
		start := time.Now()
		for _, client := range []*Client{a, b} {
			if _, err := client.GetVideoPlayerDetailsContext(t.Context(), "abcdefghijk"); err != nil || time.Since(start) != 0 {
				t.Fatalf("first request after %v: %v", time.Since(start), err)
			}
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
		defer cancel()
		if _, err := a.GetVideoPlayerDetailsContext(ctx, "abcdefghijk"); !errors.Is(err, context.DeadlineExceeded) || calls != 2 {
			t.Fatalf("expected deadline before dispatch, got %v after %d calls", err, calls)
		}
		if _, err := a.GetVideoPlayerDetailsContext(t.Context(), "abcdefghijk"); err != nil || time.Since(start) != 40*time.Millisecond || calls != 3 {
			t.Fatalf("after cancellation: %v, elapsed=%v, calls=%d", err, time.Since(start), calls)
		}
	})
}

package youtube

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cufee/feedlr-yt/internal/api/youtube/core"
	"github.com/cufee/feedlr-yt/tests/mock"
)

func playerClient(t *testing.T, fetch func(context.Context, string) (core.Video, error)) *Client {
	t.Helper()
	c, err := NewClientWithHTTPClient("key", mock.Metadata{GetVideo: fetch}, &http.Client{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func publicVideo(id string) core.Video {
	v := core.Video{ID: id, Title: "Video", ChannelID: testPageChannelID}
	v.Availability.Status = "OK"
	v.ContentKind.Kind = "video"
	return v
}

func TestPlayerClassification(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  func(*core.Video)
		want VideoType
	}{
		{"live", func(v *core.Video) { v.IsLive = true }, VideoTypeLiveStream},
		{"upcoming", func(v *core.Video) { v.IsUpcoming = true; v.Availability.Status = "LIVE_STREAM_OFFLINE" }, VideoTypeUpcomingStream},
		{"recording without duration", func(v *core.Video) { v.IsLiveContent = true }, VideoTypeStreamRecording},
		{"processing recording", func(v *core.Video) { v.IsLiveContent = true; v.Availability.Status = "LIVE_STREAM_OFFLINE" }, VideoTypeStreamRecording},
		{"short", func(v *core.Video) { v.ContentKind.Kind = "short" }, VideoTypeShort},
		{"missing kind", func(v *core.Video) { v.ContentKind.Kind = "" }, VideoTypeFailed},
		{"watch page did not identify a Short", func(v *core.Video) {
			v.ContentKind.Kind = "unknown"
			v.Sources = []string{"player", "watch_page"}
		}, VideoTypeFailed},
		{"dated watch page misidentified a Short", func(v *core.Video) {
			v.ContentKind.Source = "page_metadata"
			v.PublishedDate = "2026-01-27"
		}, VideoTypeFailed},
		{"unknown without watch page", func(v *core.Video) {
			v.ContentKind.Kind = "unknown"
			v.Sources = []string{"player"}
		}, VideoTypeFailed},
		{"private", func(v *core.Video) { v.IsPrivate = true; v.Availability.Status = "LOGIN_REQUIRED" }, VideoTypePrivate},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := playerClient(t, func(_ context.Context, id string) (core.Video, error) {
				v := publicVideo(id)
				tc.set(&v)
				return v, nil
			})
			got, err := c.GetVideoPlayerDetailsContext(t.Context(), "abcdefghijk")
			if err != nil || got.Type != tc.want || got.Duration != 0 || got.Video.Duration != 0 {
				t.Fatalf("player returned %+v, %v; want %s", got, err, tc.want)
			}
			if tc.want == VideoTypePrivate && (got.ChannelID != "" || got.Title != "") {
				t.Fatal("refusal exposed private metadata")
			}
		})
	}
}

func TestPublicationDateDoesNotInventAnUploadTime(t *testing.T) {
	v := publicVideo("abcdefghijk")
	v.PublishedDate = "2026-01-02"
	c := playerClient(t, func(context.Context, string) (core.Video, error) { return v, nil })
	got, err := c.GetVideoPlayerDetailsContext(t.Context(), v.ID)
	if err != nil || !got.PublishedAt.IsZero() {
		t.Fatalf("a date alone would prevent channel sync from supplying the time: %+v, %v", got, err)
	}
	midnight := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	v.PublishedAt = new(midnight.Unix())
	got, err = c.GetVideoPlayerDetailsContext(t.Context(), v.ID)
	if err != nil || !got.PublishedAt.Equal(midnight) {
		t.Fatalf("lost an explicit midnight timestamp: %+v, %v", got, err)
	}
}

func TestRestrictedDetailsRemainUsableForHistory(t *testing.T) {
	v := publicVideo("abcdefghijk")
	v.Availability.Status = "UNPLAYABLE"
	v.DurationSeconds = new(77.0)
	v.Chapters = []core.Chapter{{Title: "Intro"}}
	c := playerClient(t, func(context.Context, string) (core.Video, error) { return v, nil })
	details, err := c.GetVideoPlayerDetailsContext(t.Context(), v.ID)
	if err != nil || details.Title != v.Title || details.ChannelID != v.ChannelID || details.Duration != 77 {
		t.Fatalf("missing history metadata: %+v, %v", details, err)
	}
	if timeline, err := c.GetVideoTimeline(t.Context(), v.ID, 77); !errors.Is(err, ErrUnavailable) || len(timeline.Chapters) != 0 {
		t.Fatalf("restricted timeline: %+v, %v", timeline, err)
	}
	v.Title = ""
	if got, err := c.GetVideoPlayerDetailsContext(t.Context(), v.ID); got != nil || !errors.Is(err, ErrUnavailable) {
		t.Fatalf("incomplete refusal: %+v, %v", got, err)
	}
}

func TestPlayerRetryAndDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		refusal := &core.Error{Code: "request_failed", Status: new(http.StatusProxyAuthRequired)}
		attempts := 0
		proxy, err := NewClientWithHTTPClient("key", mock.Metadata{
			GetVideo: func(_ context.Context, id string) (core.Video, error) {
				attempts++
				if attempts == 3 {
					return publicVideo(id), nil
				}
				return core.Video{}, refusal
			},
			GetPlayerOnly: func(_ context.Context, id string) (core.Video, error) {
				v := publicVideo(id)
				v.ContentKind.Kind = "unknown"
				return v, nil
			},
		}, &http.Client{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := proxy.GetVideoPlayerDetailsContext(t.Context(), "abcdefghijk"); err != nil || got == nil || attempts != 3 {
			t.Fatalf("transient proxy refusal: %v, attempts=%d", err, attempts)
		}
		if _, err := proxy.GetVideoPlayerDetailsContext(t.Context(), "abcdefghijk"); !errors.Is(err, refusal) || attempts != 6 {
			t.Fatalf("persistent proxy refusal: %v, attempts=%d", err, attempts)
		}
		for _, status := range []int{407, 403, 429} {
			refusal.Status = &status
			got, err := proxy.GetVideoForImport(t.Context(), "abcdefghijk")
			if err != nil || got == nil || got.Type != VideoTypeFailed || got.Title != "Video" {
				t.Errorf("cold import after HTTP %d must keep player details outside the feed: %+v, %v", status, got, err)
			}
		}
		if attempts != 11 {
			t.Fatalf("unexpected watch page retries: %d", attempts)
		}

		calls := 0
		c := playerClient(t, func(ctx context.Context, id string) (core.Video, error) {
			calls++
			switch calls {
			case 1:
				return core.Video{}, &core.Error{Code: "network"}
			case 2:
				v := publicVideo(id)
				v.Availability.Status = "LOGIN_REQUIRED"
				v.Availability.Reason = "Sign in to confirm you are not a bot"
				return v, nil
			default:
				<-ctx.Done()
				return core.Video{}, ctx.Err()
			}
		})
		if got, err := c.GetVideoForImport(t.Context(), "abcdefghijk"); got != nil || !errors.Is(err, ErrLoginRequired) || calls != 2 {
			t.Fatalf("retry network failure but not refusal: %+v, %v, calls=%d", got, err, calls)
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if _, err := c.GetVideoForImport(ctx, "abcdefghijk"); !errors.Is(err, context.DeadlineExceeded) || calls != 3 {
			t.Fatalf("stalled player: %v, calls=%d", err, calls)
		}
	})
}

func TestPlaylistKeepsGoodVideosAcrossFailuresAndRefusals(t *testing.T) {
	failed := errors.New("metadata failed")
	metadata := mock.Metadata{GetVideo: func(_ context.Context, id string) (core.Video, error) {
		v := publicVideo(id)
		switch id {
		case "failed00000":
			return core.Video{}, failed
		case "denied00000":
			v.Availability.Status = "UNPLAYABLE"
		case "short000000":
			v.ContentKind.Kind = "short"
		case "brief000000":
			v.ContentKind.Kind = "video"
			v.DurationSeconds = new(42.0)
		case "older000000", "newer000000":
		default:
			t.Errorf("unexpected lookup %s", id)
		}
		return v, nil
	}}
	h := &http.Client{Transport: mock.Transport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/youtube/v3/playlistItems" || r.URL.Query().Get("playlistId") != "uploads" {
			t.Fatalf("unexpected request: %s", r.URL.Path)
		}
		return mock.Response(200, `{"items":[null,{},{"snippet":{}},
			{"snippet":{"resourceId":{"videoId":"skip0000000"}}},
			{"snippet":{"resourceId":{"videoId":"failed00000"}}},
			{"snippet":{"publishedAt":"2026-01-04T01:00:00Z","resourceId":{"videoId":"denied00000"}}},
			{"snippet":{"resourceId":{"videoId":"short000000"}}},
			{"snippet":{"publishedAt":"2026-01-03T01:00:00Z","resourceId":{"videoId":"newer000000"}}},
			{"snippet":{"title":"#shorts","publishedAt":"2026-01-02T01:00:00Z","resourceId":{"videoId":"brief000000"}}},
			{"snippet":{"publishedAt":"2026-01-01T01:00:00Z","resourceId":{"videoId":"older000000"}}}]}`), nil
	})}
	c, err := NewClientWithHTTPClient("key", metadata, h, nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err := c.GetPlaylistVideosContext(t.Context(), "uploads", time.Time{}, 2, "skip0000000")
	if !errors.Is(err, failed) || len(got) != 2 || got[0].ID != "brief000000" || got[0].Duration != 42 || got[1].ID != "newer000000" {
		t.Fatalf("partial batch: %+v, %v", got, err)
	}
	// Only the rechecks remain eligible once the cutoff advances.
	got, _, err = c.GetChannelUploads(t.Context(), "uploads", time.Time{}, 2,
		[]string{"skip0000000", "failed00000"}, []string{"newer000000", "brief000000"})
	if err != nil || len(got) != 2 || got[0].ID != "older000000" || got[1].ID != "newer000000" {
		t.Fatalf("rechecks displaced a new upload: %+v, %v", got, err)
	}
}

func TestUploadDeadlineKeepsResultsUnlessCallerCanceled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var freshAt time.Time
		metadata := mock.Metadata{GetVideo: func(ctx context.Context, id string) (core.Video, error) {
			if id == "first000000" {
				freshAt = time.Now()
				return publicVideo(id), nil
			}
			<-ctx.Done()
			return core.Video{}, ctx.Err()
		}}
		h := &http.Client{Transport: mock.Transport(func(*http.Request) (*http.Response, error) {
			items := `{"snippet":{"resourceId":{"videoId":"first000000"}}}` + strings.Repeat(`,{"snippet":{"resourceId":{"videoId":"stalled0000"}}}`, 15)
			return mock.Response(200, `{"items":[`+items+`]}`), nil
		})}
		c, err := NewClientWithHTTPClient("key", metadata, h, nil)
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		got, err := c.GetPlaylistVideosContext(t.Context(), "uploads", time.Time{}, 3)
		if !errors.Is(err, context.DeadlineExceeded) || len(got) != 1 || time.Since(start) > 30*time.Second {
			t.Fatalf("batch deadline: %v, %v, after %v", got, err, time.Since(start))
		}
		got, _, err = c.GetChannelUploads(t.Context(), "uploads", time.Time{}, 3, nil, []string{"stalled0000"})
		if err != nil || len(got) != 1 || time.Since(freshAt) != 5*time.Second {
			t.Fatalf("restricted recheck: %v, %v, after %v", got, err, time.Since(freshAt))
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if got, err := c.GetPlaylistVideosContext(ctx, "uploads", time.Time{}, 3); len(got) != 0 || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("caller deadline: %v, %v", got, err)
		}
	})
}

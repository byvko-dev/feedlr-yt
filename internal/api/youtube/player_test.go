package youtube

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cufee/feedlr-yt/tests/mock"
)

func playerClient(t *testing.T, respond mock.Transport) *Client {
	t.Helper()
	return authenticatedClient(t, t.Context(), "key", func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/o/oauth2/token":
			return mock.Response(200, `{"access_token":"access","expires_in":3600}`), nil
		case "/sw.js_data":
			return webContextResponse("version"), nil
		case "/youtube/v3/playlistItems", "/youtubei/v1/player", "/shorts/video":
			return respond(r)
		default:
			t.Errorf("unexpected request: %s", r.URL)
			return nil, errors.New("unexpected request")
		}
	})
}

func TestPlayerClassification(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		want       VideoType
	}{
		{"live", `{"videoDetails":{"isLiveContent":true,"isLive":true}}`, VideoTypeLiveStream},
		{"upcoming", `{"videoDetails":{"isLiveContent":true}}`, VideoTypeUpcomingStream},
		{"recording", `{"videoDetails":{"isLiveContent":true,"lengthSeconds":"45"}}`, VideoTypeStreamRecording},
		{"private", `{"playabilityStatus":{"status":"LOGIN_REQUIRED","messages":["This is a private video"]}}`, VideoTypePrivate},
		{"restricted", `{"playabilityStatus":{"status":"LOGIN_REQUIRED","reason":"Age restricted"}}`, VideoTypeFailed},
		{"vertical", `{"streamingData":{"adaptiveFormats":[{"width":405,"height":720}]}}`, VideoTypeShort},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := playerClient(t, func(r *http.Request) (*http.Response, error) {
				if r.Method != http.MethodPost {
					t.Fatalf("unexpected probe %s", r.URL)
				}
				return mock.Response(200, tc.body), nil
			})
			if got, err := c.GetVideoPlayerDetailsContext(t.Context(), "video"); err != nil || got.Type != tc.want {
				t.Fatalf("player returned %+v, %v; want %s", got, err, tc.want)
			}
		})
	}
}

func TestPlayerShortsProbe(t *testing.T) {
	for _, tc := range []struct {
		name      string
		head, get int
		want      VideoType
	}{
		{"direct", 200, 0, VideoTypeShort},
		{"watch redirect", 303, 0, VideoTypeVideo},
		{"HEAD unsupported", 405, 200, VideoTypeShort},
		{"both probes unavailable", 503, 503, VideoTypeVideo},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var agent string
			var probes []string
			c := playerClient(t, func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/youtubei/v1/player" {
					agent = r.UserAgent()
					return mock.Response(200, `{"videoDetails":{"lengthSeconds":"bad"},"microformat":{"playerMicroformatRenderer":{"lengthSeconds":"170","externalChannelId":"channel","ownerChannelName":"owner"}}}`), nil
				}
				if agent == "" || r.UserAgent() != agent {
					t.Error("lost player user agent")
				}
				probes = append(probes, r.Method)
				if r.Method == http.MethodHead {
					resp := mock.Response(tc.head, "")
					if tc.head == 303 {
						resp.Header.Set("Location", "/watch?v=video")
					}
					return resp, nil
				}
				if r.Header.Get("Range") != "bytes=0-0" {
					t.Error("unbounded GET probe")
				}
				return mock.Response(tc.get, ""), nil
			})
			got, err := c.GetVideoPlayerDetailsContext(t.Context(), "video")
			if err != nil || got.Type != tc.want || got.Duration != 170 || got.ChannelID != "channel" || got.ChannelTitle != "owner" {
				t.Fatalf("player: %+v, %v", got, err)
			}
			want := []string{"HEAD"}
			if tc.get != 0 {
				want = append(want, "GET")
			}
			if !slices.Equal(probes, want) {
				t.Fatalf("unexpected probes %v", probes)
			}
		})
	}
}

func TestPlaylistUsesPlayerTagsWhenShortsProbeFails(t *testing.T) {
	for title, want := range map[string]int{"Clip #shorts": 0, "Clip": 1} {
		t.Run(title, func(t *testing.T) {
			probes := 0
			c := playerClient(t, func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/youtube/v3/playlistItems":
					return mock.Response(200, `{"items":[{"snippet":{"title":"Clip","resourceId":{"videoId":"video"}}}]}`), nil
				case "/youtubei/v1/player":
					return mock.Response(200, `{"videoDetails":{"title":"`+title+`","lengthSeconds":"170"}}`), nil
				default:
					probes++
					return mock.Response(503, ""), nil
				}
			})
			videos, err := c.GetPlaylistVideosContext(t.Context(), "uploads", time.Time{}, 1)
			if err != nil || probes != 2 || len(videos) != want {
				t.Fatalf("uploads: %v, %v, probes=%d; want %d videos", videos, err, probes, want)
			}
		})
	}
}

func TestPlayerRetryAndDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		c := playerClient(t, func(r *http.Request) (*http.Response, error) {
			calls++
			switch calls {
			case 1:
				return mock.Response(503, `{}`), nil
			case 2:
				return mock.Response(200, `{"videoDetails":`), nil
			case 3:
				return mock.Response(200, `{"playabilityStatus":{"status":"LOGIN_REQUIRED","reason":"Sign in to confirm you’re not a bot"}}`), nil
			case 4:
				return mock.Response(200, `{"playabilityStatus":{"status":"LOGIN_REQUIRED","messages":["Confirm you are not a bot"]}}`), nil
			default:
				return mock.Stall(r)
			}
		})
		if got, err := c.GetVideoPlayerDetailsContext(t.Context(), "video"); got != nil || !errors.Is(err, ErrLoginRequired) || calls != 4 {
			t.Fatalf("exhausted retries: %+v, %v, calls=%d", got, err, calls)
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if _, err := c.GetVideoPlayerDetailsContext(ctx, "video"); !errors.Is(err, context.DeadlineExceeded) || calls != 5 {
			t.Fatalf("stalled player: %v, calls=%d", err, calls)
		}
	})
}

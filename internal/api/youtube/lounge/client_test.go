package lounge

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/cufee/feedlr-yt/tests/mock"
)

func chunk(body string) string { return fmt.Sprintf("%d\n%s\n", len(body)+1, body) }

func TestSubscribeResumesAfterLastCompleteChunk(t *testing.T) {
	var ids []int64
	poll := 0
	c := NewClient(&http.Client{Transport: mock.Transport(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodPost {
			return mock.Response(200, chunk(`[[1,["c","sid"]],[2,["S","gs"]]]`)+chunk(`[[3,["nowPlaying",{"videoId":"abc","currentTime":"10.5","duration":120,"state":1}]]]`)), nil
		}
		poll++
		q := r.URL.Query()
		if q.Get("SID") != "sid" || q.Get("gsessionid") != "gs" || q.Get("loungeIdToken") != "token" {
			t.Fatalf("session lost: %v", q)
		}
		if poll == 1 {
			if !slices.Equal(ids, []int64{3}) || q.Get("AID") != "3" {
				t.Fatalf("initial playback not delivered before poll: %v, %v", ids, q)
			}
			return mock.Response(200, chunk(`[null,[4], ["bad",["noop"]], [5,[]], [6,[null]], ["7",["onStateChange",{"currentTime":11}]]]`)+"40\n[[8,[\"noop\"]]\n"), nil
		}
		if q.Get("AID") != "7" {
			t.Fatalf("incorrect resume cursor: %v", q)
		}
		return mock.Response(200, chunk(`[[8,["noop"]]]`)), nil
	})}, nil)
	s, err := c.Connect(t.Context(), "screen", "token", "remote")
	if err != nil {
		t.Fatal(err)
	}
	onEvent := func(e Event) error {
		ids = append(ids, e.ID)
		if e.ID == 3 {
			p, ok := ExtractPlaybackEvent(e)
			if !ok || !p.HasVideoID || p.VideoID != "abc" || !p.HasCurrentTime || p.CurrentTime != 10.5 || !p.HasDuration || p.Duration != 120 || p.State != "1" {
				t.Errorf("playback: %+v", p)
			}
		}
		return nil
	}
	if err := c.Subscribe(t.Context(), s, onEvent); err == nil || !slices.Equal(ids, []int64{3, 7}) {
		t.Fatalf("incomplete stream: %v, %v", ids, err)
	}
	if err := c.Subscribe(t.Context(), s, onEvent); err != nil || !slices.Equal(ids, []int64{3, 7, 8}) {
		t.Fatalf("resumed stream: %v, %v", ids, err)
	}
}

func TestConnectRejectsBrokenSessions(t *testing.T) {
	bound := chunk(`[[1,["c","sid"]],[2,["S","gs"]]]`)
	for name, body := range map[string]io.Reader{
		"missing session":        strings.NewReader(chunk(`[[1,["c","sid"]]]`)),
		"bad length":             strings.NewReader(bound + "invalid\n[]\n"),
		"short frame":            strings.NewReader(bound + "2\n[]\n"),
		"malformed JSON":         strings.NewReader(bound + chunk(`[[3,`)),
		"interrupted after bind": io.MultiReader(strings.NewReader(bound), iotest.ErrReader(io.ErrUnexpectedEOF)),
	} {
		t.Run(name, func(t *testing.T) {
			c := NewClient(&http.Client{Transport: mock.Transport(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: 200, Body: io.NopCloser(body)}, nil
			})}, nil)
			if s, err := c.Connect(t.Context(), "screen", "token", ""); err == nil || s != nil {
				t.Fatalf("session: %+v, %v", s, err)
			}
		})
	}
}

func TestPlaybackSnapshotIdentityAndInvalidTimes(t *testing.T) {
	for _, value := range []any{"NaN", "+Inf", "-Inf", "-1", -1.0, nil, "bad"} {
		p, ok := ExtractPlaybackEvent(Event{Type: "nowPlaying", Args: []any{map[string]any{"videoId": "video", "currentTime": value}}})
		if !ok || p.HasCurrentTime {
			t.Errorf("invalid currentTime %v was accepted: %+v", value, p)
		}
	}
	for _, kind := range []string{"nowPlaying", "onStateChange"} {
		p, ok := ExtractPlaybackEvent(Event{Type: kind, Args: []any{map[string]any{"videoId": ""}}})
		if !ok || !p.HasVideoID || p.VideoID != "" {
			t.Errorf("lost explicit empty video ID: %+v, %v", p, ok)
		}
	}
	p, ok := ExtractPlaybackEvent(Event{Type: "onStateChange", Args: []any{map[string]any{"currentTime": "0", "state": "2"}}})
	if !ok || p.HasVideoID || !p.HasCurrentTime {
		t.Fatalf("lost partial state event: %+v", p)
	}
	if _, ok := ExtractPlaybackEvent(Event{Type: "nowPlaying", Args: []any{map[string]any{}}}); !ok {
		t.Fatal("empty snapshot must clear playback")
	}
}

func TestCommandsSerializeDispatchWithoutBlockingEvents(t *testing.T) {
	session := &Session{SID: "sid", GSessionID: "gsid", commandOffset: 1}
	calls := 0
	client := NewClient(&http.Client{Transport: mock.Transport(func(r *http.Request) (*http.Response, error) {
		calls++
		// Mutex contention is not a durable synctest block. Check the two locks
		// during dispatch instead of sleeping and hoping a poll ran.
		if session.commandMu.TryLock() {
			session.commandMu.Unlock()
			t.Error("another command could overtake the in-flight request")
		}
		if !session.mu.TryLock() {
			t.Fatal("command blocked stream processing")
		}
		session.mu.Unlock()
		if err := r.ParseForm(); err != nil {
			t.Fatal(err)
		}
		if r.URL.Query().Get("RID") != fmt.Sprint(calls+1) || r.PostForm.Get("ofs") != fmt.Sprint(calls) || r.URL.Query().Get("AID") != fmt.Sprint(calls-1) {
			t.Errorf("out of order request: %v", r.Form)
		}
		session.applyEvents([]Event{{ID: int64(calls), Type: "noop"}})
		return mock.Response(200, ""), nil
	})}, nil)
	if err := client.SeekTo(t.Context(), session, 1200); err != nil {
		t.Fatal(err)
	}
	if err := client.PlayVideo(t.Context(), session, "video", 0); err != nil {
		t.Fatal(err)
	}
	if err := client.GetNowPlaying(t.Context(), session); err != nil || calls != 3 {
		t.Fatalf("poll: %v, calls=%d", err, calls)
	}
}

func TestCommandHonorsEarlierDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := NewClient(&http.Client{Transport: mock.Transport(mock.Stall)}, nil)
		s := &Session{SID: "sid", GSessionID: "gs"}
		for _, parent := range []time.Duration{time.Hour, time.Second} {
			start := time.Now()
			ctx, cancel := context.WithTimeout(t.Context(), parent)
			err := c.GetNowPlaying(ctx, s)
			cancel()
			if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != min(parent, 12*time.Second) {
				t.Fatalf("parent %v: %v after %v", parent, err, time.Since(start))
			}
		}
	})
}

func TestPairingAndTokenRefresh(t *testing.T) {
	for _, tc := range []struct {
		name string
		call func(*Client, context.Context, string) (Screen, error)
		body string
		want Screen
	}{
		{"pair", (*Client).PairWithCode, `{"screen":{"screenId":"id","name":"TV","loungeToken":"a"}}`, Screen{ID: "id", Name: "TV", LoungeToken: "a"}},
		{"no token", (*Client).PairWithCode, `{"screen":{"screenId":"id"}}`, Screen{}},
		{"truncated", (*Client).PairWithCode, `{"screen":`, Screen{}},
		{"refresh", (*Client).RefreshLoungeToken, `{"screens":[{"screenId":"id","loungeToken":"b"}]}`, Screen{ID: "id", LoungeToken: "b"}},
		{"no screens", (*Client).RefreshLoungeToken, `{"screens":[]}`, Screen{}},
		{"missing id", (*Client).RefreshLoungeToken, `{"screens":[{"loungeToken":"b"}]}`, Screen{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := NewClient(&http.Client{Transport: mock.Transport(func(*http.Request) (*http.Response, error) { return mock.Response(200, tc.body), nil })}, nil)
			got, err := tc.call(c, t.Context(), "id")
			if got != tc.want || (err == nil) != (tc.want.ID != "") {
				t.Fatalf("screen: %+v, %v", got, err)
			}
		})
	}
}

func TestExtractScreenPresence(t *testing.T) {
	status := func(devices any) Event {
		return Event{Type: "loungeStatus", Args: []any{map[string]any{"devices": devices}}}
	}
	for _, tt := range []struct {
		name   string
		event  Event
		online bool
		known  bool
	}{
		{"cloud session", Event{Type: "c", Args: []any{"sid"}}, false, false},
		{"playback", Event{Type: "nowPlaying", Args: []any{map[string]any{"videoId": "video"}}}, false, false},
		{"receiver", status(`[{"type":"REMOTE_CONTROL"},{"type":"LOUNGE_SCREEN"}]`), true, true},
		{"remote only", status(`[{"type":"REMOTE_CONTROL"}]`), false, true},
		{"empty devices", status(`[]`), false, true},
		{"direct array", status([]any{map[string]any{"type": "LOUNGE_SCREEN"}}), true, true},
		{"disconnected", Event{Type: "loungeScreenDisconnected"}, false, true},
		{"missing args", Event{Type: "loungeStatus"}, false, true},
		{"invalid args", Event{Type: "loungeStatus", Args: []any{"invalid"}}, false, true},
		{"missing devices", Event{Type: "loungeStatus", Args: []any{map[string]any{}}}, false, true},
		{"malformed JSON", status(`[{"type":"LOUNGE_SCREEN"}`), false, true},
		{"null devices", status(`null`), false, true},
		{"invalid devices", status(42), false, true},
		{"object instead of array", status(`{"type":"LOUNGE_SCREEN"}`), false, true},
		{"invalid device", status(`[null]`), false, true},
		{"missing device type", status(`[{}]`), false, true},
		{"invalid device type", status(`[{"type":42}]`), false, true},
		{"malformed entry after receiver", status(`[{"type":"LOUNGE_SCREEN"},42]`), false, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			online, known := ExtractScreenPresence(tt.event)
			if online != tt.online || known != tt.known {
				t.Fatalf("presence = (%v, %v), want (%v, %v)", online, known, tt.online, tt.known)
			}
		})
	}
}

func TestPlayVideoPayload(t *testing.T) {
	for _, position := range []float64{0, 123.456} {
		t.Run(fmt.Sprint(position), func(t *testing.T) {
			session := &Session{SID: "sid", GSessionID: "gsid", commandOffset: 1}
			called := false
			client := NewClient(&http.Client{Transport: mock.Transport(func(r *http.Request) (*http.Response, error) {
				called = true
				if r.Method != http.MethodPost || r.URL.Path != "/api/lounge/bc/bind" {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
				}
				if err := r.ParseForm(); err != nil {
					t.Fatal(err)
				}
				for key, want := range map[string]string{
					"req0__sc":         "setPlaylist",
					"req0_videoId":     "video-1",
					"req0_currentTime": fmt.Sprintf("%.3f", position),
					"count":            "1",
					"ofs":              "1",
				} {
					if got := r.PostForm.Get(key); got != want {
						t.Errorf("%s = %q, want %q", key, got, want)
					}
				}
				if r.URL.Query().Get("RID") != "2" || r.URL.Query().Get("SID") != "sid" {
					t.Error("missing command session identifiers")
				}
				return mock.Response(http.StatusOK, ""), nil
			})}, nil)

			if err := client.PlayVideo(t.Context(), session, " video-1 ", position); err != nil {
				t.Fatal(err)
			}
			if !called {
				t.Fatal("video command was not sent")
			}
		})
	}
}

func TestPlayVideoPropagatesCommandErrors(t *testing.T) {
	transportError := errors.New("transport failed")
	for _, tt := range []struct {
		name   string
		status int
		body   string
		err    error
		want   error
	}{
		{"expired auth", http.StatusUnauthorized, "Expired", nil, ErrAuthExpired},
		{"unknown session", http.StatusBadRequest, "Unknown SID", nil, ErrUnknownSID},
		{"gone session", http.StatusGone, "Gone", nil, ErrSessionGone},
		{"transport error", 0, "", transportError, transportError},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client := NewClient(&http.Client{Transport: mock.Transport(func(r *http.Request) (*http.Response, error) {
				if tt.err != nil {
					return nil, tt.err
				}
				return mock.Response(tt.status, tt.body), nil
			})}, nil)

			session := &Session{SID: "sid", GSessionID: "gsid", commandOffset: 1}
			if err := client.PlayVideo(t.Context(), session, "video", 0); !errors.Is(err, tt.want) {
				t.Fatalf("command error = %v, want %v", err, tt.want)
			}
		})
	}
}

func TestPlayVideoDoesNotSucceedAfterResponseBodyFailure(t *testing.T) {
	bodyError := errors.New("response body interrupted")
	for _, tt := range []struct {
		name    string
		cancel  bool
		readErr error
		want    error
	}{
		{"body read error", false, bodyError, bodyError},
		{"canceled while reading body", true, bodyError, context.Canceled},
		{"canceled with clean EOF", true, nil, context.Canceled},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			reader, writer := io.Pipe()
			defer writer.Close()
			client := NewClient(&http.Client{Transport: mock.Transport(func(r *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Body: reader, Header: make(http.Header)}, nil
			})}, nil)

			session := &Session{SID: "sid", GSessionID: "gsid", commandOffset: 1}
			done := make(chan error, 1)
			go func() {
				defer reader.Close()
				done <- client.PlayVideo(ctx, session, "video", 0)
			}()
			// Write completes only once PlayVideo is reading the HTTP 200 body.
			if _, err := writer.Write([]byte("partial response")); err != nil {
				t.Fatal(err)
			}
			if tt.cancel {
				cancel()
			}
			writer.CloseWithError(tt.readErr)
			if err := <-done; !errors.Is(err, tt.want) {
				t.Fatalf("command error = %v, want %v", err, tt.want)
			}
		})
	}
}

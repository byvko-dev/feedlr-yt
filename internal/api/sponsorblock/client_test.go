package sponsorblock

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

func TestVideoSegments(t *testing.T) {
	transport := mock.Transport(func(r *http.Request) (*http.Response, error) {
		q := r.URL.Query()
		if q.Get("videoID") != "a&b" || !slices.Equal(q["category"], []string{"sponsor", "selfpromo", "interaction"}) {
			t.Errorf("unexpected query: %v", q)
		}
		return mock.Response(200, `[{"UUID":"`+r.URL.Path+`","category":"sponsor","segment":[1.25,5]}]`), nil
	})
	a := NewClient(" https://sb.test/first/ ", transport)
	b := NewClient("https://sb.test/second", transport)
	for client, want := range map[*Client]string{a: "/first/skipSegments/", b: "/second/skipSegments/"} {
		segments, err := client.GetVideoSegmentsContext(t.Context(), "a&b")
		if err != nil || len(segments) != 1 || segments[0].UUID != want || !slices.Equal(segments[0].Segment, []float64{1.25, 5}) {
			t.Fatalf("got %v, %v; want %q", segments, err, want)
		}
	}
}

func TestMissingOrBrokenSegments(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  int
		body    string
		wantErr bool
	}{
		{"missing", 404, "not found", false},
		{"unavailable", 503, "[]", true},
		{"truncated", 200, `[{"segment":[0,3]},`, true},
		{"bad endpoint", 200, `[{"segment":[0,3]},{"segment":[4,"bad"]}]`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := NewClient("https://sb.test", mock.Transport(func(r *http.Request) (*http.Response, error) {
				if !slices.Equal(r.URL.Query()["category"], []string{"intro"}) {
					t.Errorf("unexpected categories %v", r.URL.Query())
				}
				return mock.Response(tc.status, tc.body), nil
			}))
			if got, err := client.GetVideoSegmentsContext(t.Context(), "video", Intro); len(got) != 0 || (err != nil) != tc.wantErr {
				t.Fatalf("segments: %v, %v", got, err)
			}
		})
	}
}

func TestSegmentTimeoutDistinguishesCallerDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := NewClient("https://sb.test", mock.Transport(mock.Stall))
		start := time.Now()
		if _, err := client.GetVideoSegmentsContext(t.Context(), "video"); !errors.Is(err, ErrRequestTimeout) || time.Since(start) != 500*time.Millisecond {
			t.Fatalf("provider timed out after %v: %v", time.Since(start), err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
		defer cancel()
		if _, err := client.GetVideoSegmentsContext(ctx, "video"); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("caller deadline: %v", err)
		}
	})
}

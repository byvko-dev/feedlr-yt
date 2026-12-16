package podcastindex

import (
	"context"
	"crypto/sha1"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"testing"
	"testing/iotest"
	"testing/synctest"

	"github.com/cufee/feedlr-yt/tests/mock"
)

func TestClientIsolation(t *testing.T) {
	for _, credentials := range [][2]string{{" ", "secret"}, {"key", ""}} {
		if NewClient(credentials[0], credentials[1], nil, nil) != nil {
			t.Fatal("incomplete credentials did not disable discovery")
		}
	}
	for _, key := range []string{"one", "two"} {
		t.Run(key, func(t *testing.T) {
			transport := mock.Transport(func(r *http.Request) (*http.Response, error) {
				date := r.Header.Get("X-Auth-Date")
				want := fmt.Sprintf("%x", sha1.Sum([]byte(key+key+"-secret"+date)))
				if date == "" || r.Header.Get("X-Auth-Key") != key || r.Header.Get("Authorization") != want {
					t.Error("request used the wrong credentials")
				}
				if q := r.URL.Query(); q.Get("q") != "a & b" || q.Get("max") != "4" {
					t.Errorf("unexpected query %v", q)
				}
				return mock.Response(200, `{"feeds":[null,{},
					{"originalUrl":"https://example.org/rss","ownerName":"owner","image":"cover"},
					{"url":"https://example.org/new","originalUrl":"old","author":"host","ownerName":"owner","artwork":"new","image":"old","episodeCount":7}]}`), nil
			})
			c := NewClient(key, key+"-secret", nil, transport)
			t.Parallel()
			feeds, err := c.SearchPodcasts(t.Context(), "a & b", 0)
			want := []Podcast{
				{FeedURL: "https://example.org/rss", Author: "owner", ArtworkURL: "cover"},
				{FeedURL: "https://example.org/new", Author: "host", ArtworkURL: "new", EpisodeCount: 7},
			}
			if err != nil || !slices.Equal(feeds, want) {
				t.Fatalf("search returned %v, %v", feeds, err)
			}
		})
	}
}

func TestSearchRejectsFailedResponses(t *testing.T) {
	for name, resp := range map[string]*http.Response{
		"rate limited": mock.Response(429, `{"feeds":[]}`),
		"truncated":    mock.Response(200, `{"feeds":[{"url":"https://example.org/rss"},`),
		"read failure": {StatusCode: 200, Body: io.NopCloser(iotest.ErrReader(io.ErrUnexpectedEOF))},
	} {
		t.Run(name, func(t *testing.T) {
			c := NewClient("key", "secret", nil, mock.Transport(func(*http.Request) (*http.Response, error) { return resp, nil }))
			if got, err := c.SearchPodcasts(t.Context(), "news", 3); got != nil || err == nil {
				t.Fatalf("search returned %v, %v", got, err)
			}
		})
	}
	synctest.Test(t, func(t *testing.T) {
		c := NewClient("key", "secret", nil, mock.Transport(mock.Stall))
		if _, err := c.SearchPodcasts(t.Context(), "news", 3); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("stalled search: %v", err)
		}
	})
}

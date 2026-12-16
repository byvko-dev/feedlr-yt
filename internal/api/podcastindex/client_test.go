package podcastindex

import (
	"crypto/sha1"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestClientIsolation(t *testing.T) {
	for _, credentials := range [][2]string{{" ", "secret"}, {"key", ""}} {
		if NewClient(credentials[0], credentials[1], nil, nil) != nil {
			t.Fatal("incomplete credentials did not disable discovery")
		}
	}
	for _, key := range []string{"one", "two"} {
		t.Run(key, func(t *testing.T) {
			transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				date := r.Header.Get("X-Auth-Date")
				want := fmt.Sprintf("%x", sha1.Sum([]byte(key+key+"-secret"+date)))
				if date == "" || r.Header.Get("X-Auth-Key") != key || r.Header.Get("Authorization") != want {
					t.Error("request used the wrong credentials")
				}
				if q := r.URL.Query(); q.Get("q") != "a & b" || q.Get("max") != "4" {
					t.Errorf("unexpected query %v", q)
				}
				body := `{"feeds":[{}, {"originalUrl":"https://example.org/rss","ownerName":"owner"}]}`
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			c := NewClient(key, key+"-secret", nil, transport)
			t.Parallel()
			feeds, err := c.SearchPodcasts(t.Context(), "a & b", 0)
			if err != nil || len(feeds) != 1 || feeds[0].Author != "owner" || feeds[0].FeedURL != "https://example.org/rss" {
				t.Fatalf("search returned %v, %v", feeds, err)
			}
		})
	}
}

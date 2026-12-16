package rss

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cufee/feedlr-yt/tests/mock"
)

const feedURL = "https://feed.example.com/rss"

func TestPersistedFeedIDs(t *testing.T) {
	// Changing these IDs would duplicate existing subscriptions and episodes.
	if got := ShowID(feedURL); got != "pc_e78d805fbec3f8fefef2" {
		t.Errorf("show ID changed: %s", got)
	}
	if got := EpisodeID(feedURL, "flightcast:episode-a"); got != "pe_1031d705010262b5a5e3" {
		t.Errorf("episode ID changed: %s", got)
	}
}

func TestParseDuration(t *testing.T) {
	for raw, want := range map[string]int{
		" 434 ": 434, "56:37": 3397, "1:23:45": 5025, "1:02:03:04": 93784,
		"": 0, "-5": 0, "1:xx": 0, "1:-2": 0, "1:2:3:4:5": 0,
	} {
		if got := ParseDuration(raw); got != want {
			t.Errorf("ParseDuration(%q) = %d, want %d", raw, got, want)
		}
	}
}

func TestFetchFeedRefresh(t *testing.T) {
	const feed = `<rss version="2.0" xmlns:itunes="http://www.itunes.com/dtds/podcast-1.0.dtd" xmlns:podcast="https://podcastindex.org/namespace/1.0">
 <channel><title>Show</title><itunes:author>Host</itunes:author><itunes:image href="https://img.test/cover"/>
  <item><link>https://example.test/b.MP3?q=1</link><pubDate>Mon, 10 Aug 2026 13:00:00 +0000</pubDate>
   <itunes:duration>broken</itunes:duration></item>
  <item><guid>bad-date</guid><pubDate>not a date</pubDate><enclosure url="https://example.test/no.mp3"/></item>
  <item><pubDate>Wed, 19 Aug 2026 15:00:00 +0000</pubDate><enclosure url="https://example.test/no-id.mp3"/></item>
  <item><link>https://example.test/post</link><pubDate>Wed, 19 Aug 2026 15:00:00 +0000</pubDate>
   <enclosure type="image/png" url="https://example.test/cover.png"/></item>
  <item><guid>a</guid><pubDate>Tue, 18 Aug 2026 15:00:00 +0000</pubDate><title> A </title>
   <enclosure type="audio/mpeg" url="https://example.test/a.mp3"/><itunes:duration>1:23:45</itunes:duration>
   <podcast:transcript url="a.txt" type="text/plain"/><podcast:transcript url="a.srt" type="application/srt"/>
   <podcast:transcript type="text/vtt"/><podcast:transcript url="https://example.test/a.vtt" type="text/vtt" language="en" rel="captions"/>
  </item>
 </channel></rss>`
	const modified = "Wed, 19 Aug 2026 15:00:00 GMT"
	c := NewClient(mock.Transport(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/rss":
			resp := mock.Response(301, "")
			resp.Header.Set("Location", "/canonical")
			return resp, nil
		case "/canonical":
			if r.Header.Get("If-None-Match") == `"v1"` && r.Header.Get("If-Modified-Since") == modified {
				return mock.Response(304, ""), nil
			}
			resp := mock.Response(200, feed)
			resp.Header.Set("ETag", `"v1"`)
			resp.Header.Set("Last-Modified", modified)
			return resp, nil
		default:
			t.Fatalf("unexpected URL %s", r.URL)
			return nil, nil
		}
	}))
	got, err := c.FetchFeed(t.Context(), feedURL, "", "")
	if err != nil || got.CanonicalURL != "https://feed.example.com/canonical" || got.NotModified || len(got.Episodes) != 2 {
		t.Fatalf("fetch: %+v, %v", got, err)
	}
	if got.Show != (Show{Title: "Show", Author: "Host", ImageURL: "https://img.test/cover"}) {
		t.Fatalf("show: %+v", got.Show)
	}
	a, b := got.Episodes[0], got.Episodes[1]
	if a.Title != "A" || a.GUID != "a" || a.MediaURL != "https://example.test/a.mp3" || a.Duration != 5025 || !a.PublishedAt.Equal(time.Date(2026, 8, 18, 15, 0, 0, 0, time.UTC)) {
		t.Fatalf("newest episode: %+v", a)
	}
	if a.Transcript == nil || *a.Transcript != (Transcript{URL: "https://example.test/a.vtt", MIMEType: "text/vtt", Language: "en", Rel: "captions"}) {
		t.Fatalf("preferred transcript: %+v", a.Transcript)
	}
	if b.GUID != "https://example.test/b.MP3?q=1" || b.MediaURL != b.GUID || b.Duration != 0 {
		t.Fatalf("link-only episode: %+v", b)
	}
	next, err := c.FetchFeed(t.Context(), got.CanonicalURL, got.ETag, got.LastModified)
	if err != nil || !next.NotModified || next.CanonicalURL != got.CanonicalURL || len(next.Episodes) != 0 {
		t.Fatalf("conditional refresh: %+v, %v", next, err)
	}
}

func TestFetchFeedFailures(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"unavailable", 503, `<rss><channel/></rss>`},
		{"truncated", 200, `<rss><channel><item><title>partial`},
		{"not a feed", 200, `upstream proxy error`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := NewClient(mock.Transport(func(*http.Request) (*http.Response, error) { return mock.Response(tc.status, tc.body), nil }))
			if got, err := c.FetchFeed(t.Context(), feedURL, "", ""); err == nil || got != nil {
				t.Fatalf("fetch returned %+v, %v", got, err)
			}
		})
	}
	synctest.Test(t, func(t *testing.T) {
		c := NewClient(mock.Transport(mock.Stall))
		if _, err := c.FetchFeed(t.Context(), feedURL, "", ""); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("stalled feed: %v", err)
		}
	})
}

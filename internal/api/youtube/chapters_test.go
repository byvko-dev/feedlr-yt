package youtube

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/cufee/feedlr-yt/internal/api/youtube/core"
	"github.com/cufee/feedlr-yt/tests/mock"
)

func TestTimelinePreservesPreviewsWithoutDuration(t *testing.T) {
	v := publicVideo("abcdefghijk")
	v.Sources = []string{"player"}
	v.Storyboard = &core.Storyboard{Count: 6, Interval: 10, Width: 160, Height: 90, Columns: 3, Rows: 2, Sheets: []string{"https://i.ytimg.com/sb/sheet.jpg"}}
	c := playerClient(t, func(context.Context, string) (core.Video, error) { return v, nil })
	timeline, err := c.GetVideoTimeline(t.Context(), v.ID, 0)
	if err == nil || timeline.Storyboard == nil {
		t.Fatalf("player-only previews must remain usable while chapters retry: %+v, %v", timeline, err)
	}
	v.Sources = append(v.Sources, "watch_page")
	timeline, err = c.GetVideoTimeline(t.Context(), v.ID, 0)
	if err == nil || timeline.Storyboard == nil {
		t.Fatalf("an undated watch page must not suppress chapter retries: %+v, %v", timeline, err)
	}
	v.PublishedDate = "2026-01-02"
	timeline, err = c.GetVideoTimeline(t.Context(), v.ID, 0)
	if err != nil || len(timeline.Chapters) != 0 || timeline.Storyboard == nil || timeline.Storyboard.Interval != 10 || len(timeline.Storyboard.Sheets) != 1 {
		t.Fatalf("missing scrub previews: %+v, %v", timeline, err)
	}
	v.Sources = append(v.Sources, "web_microformat")
	v.PublishedAt = new(int64(1767355200))
	timeline, err = c.GetVideoTimeline(t.Context(), v.ID, 0)
	if err != nil || !timeline.ChaptersUnconfirmed || timeline.Storyboard == nil {
		t.Fatalf("a player-supplied date cannot confirm that the page had no chapters: %+v, %v", timeline, err)
	}
	v.Chapters = []core.Chapter{
		{Start: 0, End: 12.5, Title: "Intro"},
		{Start: 12.5, End: 12.5, Title: "Next", Thumbnails: []core.Thumbnail{{URL: v.Storyboard.Sheets[0], Sprite: &core.Crop{X: 160, Width: 160, Height: 90}}}},
	}
	timeline, err = c.GetVideoTimeline(t.Context(), v.ID, 60)
	if err != nil || timeline.ChaptersUnconfirmed || len(timeline.Chapters) != 2 || timeline.Chapters[0].End != 12.5 || timeline.Chapters[1].End != 60 || timeline.Chapters[1].Thumbnails[0].Sprite.X != 160 || timeline.Storyboard.Duration != 60 {
		t.Fatalf("lost cached duration or chapter frame: %+v, %v", timeline, err)
	}
	v.Storyboard.Interval = 0
	timeline, err = c.GetVideoTimeline(t.Context(), v.ID, 63)
	if err != nil || timeline.Storyboard == nil || timeline.Storyboard.Interval != 10.5 {
		t.Fatalf("expected six evenly spaced previews in 63 seconds: %+v, %v", timeline.Storyboard, err)
	}
}

func TestChaptersFromDescriptionConservativeFallback(t *testing.T) {
	for _, tc := range []struct {
		description string
		duration    float64
		count       int
	}{
		{"Intro text\n0:00 Intro\n0:20 – Middle\n0:40 End\nLinks below", 60, 3},
		{"0:00 Intro\n1:20:00 Middle\n2:00:00 End", 8000, 3},
		{"0:00 Intro\n0:20 Middle", 60, 0},
		{"0:01 Intro\n0:20 Middle\n0:40 End", 60, 0},
		{"0:00 Intro\n0:05 Middle\n0:40 End", 60, 0},
		{"0:00 Intro\n0:40 Middle\n0:20 End", 60, 0},
		{"0:00 Intro\n0:20 Middle\n0:40 End", 45, 0},
		{"0:00 Intro\n0:60 Middle\n2:00 End", 180, 0},
		{"See 0:00 and 0:20 references\n0:40 End", 60, 0},
		{"0:00 Intro\nText in between\n0:20 Middle\n0:40 End", 60, 0},
	} {
		chapters := ChaptersFromDescription("abcdefghijk", tc.description, tc.duration)
		if len(chapters) != tc.count {
			t.Fatalf("%q: got %+v, want %d", tc.description, chapters, tc.count)
		}
	}
}

func TestChapterThumbnailRejectsHostsAndNonImages(t *testing.T) {
	calls := 0
	c := &Client{http: &http.Client{Transport: mock.Transport(func(r *http.Request) (*http.Response, error) {
		calls++
		return mock.Response(200, "<html>not an image</html>"), nil
	})}}
	for _, image := range []string{"http://i.ytimg.com/0.jpg", "https://localhost/0.jpg", "https://i.ytimg.com.evil.test/0.jpg", "https://i.ytimg.com:443/0.jpg", "https://user@i.ytimg.com/0.jpg"} {
		if _, _, err := c.GetChapterThumbnail(t.Context(), image); err == nil {
			t.Fatalf("accepted URL %s", image)
		}
	}
	if calls != 0 {
		t.Fatal("untrusted thumbnail made request")
	}
	if _, _, err := c.GetChapterThumbnail(t.Context(), "https://i.ytimg.com/0.jpg"); err == nil {
		t.Fatal("accepted non-image response")
	}
}

func TestChapterThumbnailValidImageRedirectAndSizeLimits(t *testing.T) {
	for _, tc := range []struct {
		name     string
		body     string
		redirect string
		wantErr  bool
	}{
		{name: "image", body: "\xff\xd8\xffsample jpeg"},
		{name: "oversized", body: "\xff\xd8\xff" + strings.Repeat("x", 2<<20), wantErr: true},
		{name: "redirect outside host", redirect: "https://example.com/0.jpg", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			c := &Client{http: &http.Client{Transport: mock.Transport(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.URL.Host != "i.ytimg.com" {
					t.Fatalf("followed external redirect to %s", r.URL)
				}
				header := make(http.Header)
				status := http.StatusOK
				if tc.redirect != "" {
					status = http.StatusFound
					header.Set("Location", tc.redirect)
				}
				return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
			})}}
			body, contentType, err := c.GetChapterThumbnail(t.Context(), "https://i.ytimg.com/0.jpg")
			if (err != nil) != tc.wantErr || calls != 1 {
				t.Fatalf("unexpected result: %v, calls %d", err, calls)
			}
			if !tc.wantErr && (string(body) != tc.body || contentType != "image/jpeg") {
				t.Fatalf("unexpected image: %q, %s", body, contentType)
			}
		})
	}
}

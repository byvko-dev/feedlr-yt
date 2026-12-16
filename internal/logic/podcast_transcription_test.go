package logic

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cufee/feedlr-yt/internal/api/openrouter"
	"github.com/cufee/feedlr-yt/tests/mock"
	"github.com/matryer/is"
)

func TestPodcastAudioChunksAndMerge(t *testing.T) {
	check := is.New(t)
	chunks, err := podcastAudioChunks(902000)
	check.NoErr(err)
	check.Equal(chunks, []podcastAudioChunk{{EndMS: 600000}, {StartMS: 598000, CoreStartMS: 600000, EndMS: 902000}})
	results := []openrouter.TranscriptionResult{
		{Segments: []openrouter.TranscriptionSegment{{Start: 0, End: 1, Text: "Yes"}, {Start: 2, End: 3, Text: "Yes"}, {Start: 598.5, End: 600, Text: "Boundary phrase"}}},
		{Segments: []openrouter.TranscriptionSegment{
			{Start: 0, End: 1, Text: "Previous chunk owns this"},
			{Start: 1, End: 3, Text: "BOUNDARY PHRASE"}, // Midpoint exactly at the boundary.
			{Start: 1.5, End: 4, Text: "Continue"},
			{Start: 294.51, End: 295.01, Text: "Hello"},
			{Start: 294.63, End: 303.15, Text: "world"},
		}},
	}
	cues, err := mergePodcastTranscription(chunks, results, 902000)
	check.NoErr(err)
	check.Equal(cues, []transcriptCue{
		{0, 0, 1000, "Yes"}, {1, 2000, 3000, "Yes"}, {2, 598500, 600000, "Boundary phrase"},
		{3, 600000, 602000, "Continue"}, {4, 892510, 893010, "Hello"}, {5, 892630, 901150, "world"},
	})
	results[1].Segments[4].End = 304.101
	_, err = mergePodcastTranscription(chunks, results, 902000)
	check.True(err != nil) // Provider drift beyond 100 ms cannot be clipped safely.
	maxChunks, err := podcastAudioChunks(14_400_000)
	check.NoErr(err)
	check.Equal(len(maxChunks), 24)
	_, err = podcastAudioChunks(14_400_001)
	check.True(err != nil)
}

func TestPodcastDownloadBoundsAndRetry(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status []int
		body   string
		length int64
		wait   time.Duration
		ok     bool
	}{
		{"known oversized", []int{200}, "short", 6, 0, false},
		{"stream oversized", []int{200}, "123456", -1, 0, false},
		{"empty", []int{200}, "", 0, 0, false},
		{"terminal", []int{403}, "", 0, 0, false},
		{"exhausted", []int{500, 502, 503}, "", 0, 3 * time.Second, false},
		{"retry after", []int{429, 408, 200}, "audio", -1, 9 * time.Second, true},
		{"cancel during backoff", []int{429}, "", 0, 5 * time.Second, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "audio")
			synctest.Test(t, func(t *testing.T) {
				check := is.New(t)
				calls := 0
				p := NewPodcastsWithTransport(nil, nil, nil, mock.Transport(func(r *http.Request) (*http.Response, error) {
					if calls >= len(tc.status) {
						t.Fatal("extra download attempt")
					}
					resp := mock.Response(tc.status[calls], tc.body)
					resp.ContentLength = tc.length
					if resp.StatusCode == 429 {
						resp.Header.Set("Retry-After", "7")
					}
					calls++
					return resp, nil
				}))
				defer p.Close()
				ctx := t.Context()
				if tc.name == "cancel during backoff" {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, 5*time.Second)
					defer cancel()
				}
				start := time.Now()
				hash, err := p.downloadPodcastAudio(ctx, "https://example.test/audio", path, 5)
				check.Equal(time.Since(start), tc.wait)
				check.Equal(calls, len(tc.status))
				check.Equal(err == nil, tc.ok)
				if ctx.Err() != nil {
					check.True(errors.Is(err, context.DeadlineExceeded))
				}
				if tc.ok {
					data, err := os.ReadFile(path)
					check.NoErr(err)
					check.Equal(string(data), "audio")
					check.Equal(hash, podcastSHA256(data))
				}
			})
		})
	}
}

func TestPodcastChunksRetainOpeningLanguage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		check := is.New(t)
		chunks, err := podcastAudioChunks(3600000)
		check.NoErr(err)
		for i := range chunks {
			chunks[i].Path = fmt.Sprint(i)
		}
		var active atomic.Int32
		ready := make(chan int, len(chunks))
		release := make(chan struct{})
		var results []openrouter.TranscriptionResult
		go func() {
			results, err = transcribePodcastAudioChunks(t.Context(), chunks, func(context.Context, podcastAudioChunk) error { return nil }, func(ctx context.Context, path, language string) (openrouter.TranscriptionResult, error) {
				if path == "0" {
					if language != "" {
						t.Error("opening must auto-detect")
					}
					return openrouter.TranscriptionResult{Language: "English", Text: path}, nil
				}
				if language != "en" || len(ready) == 0 {
					t.Errorf("upload %s before opening language: %q", path, language)
				}
				active.Add(1)
				defer active.Add(-1)
				<-release
				return openrouter.TranscriptionResult{Text: path}, nil
			}, func(i int, _ openrouter.TranscriptionResult) error { ready <- i; return nil })
		}()
		synctest.Wait()
		blocked := active.Load()
		close(release)
		synctest.Wait()
		check.NoErr(err)
		check.Equal(blocked, int32(4))
		check.Equal(len(ready), 6)
		check.Equal(<-ready, 0)
		check.Equal(len(results), 6)
		for i, result := range results {
			check.Equal(result.Text, fmt.Sprint(i))
		}
	})
	for raw, want := range map[string]string{"en-US": "en", "ru": "ru", "Russian": "ru", "unknown": ""} {
		if got := normalizedTranscriptionLanguage(raw); got != want {
			t.Errorf("%q => %q, want %q", raw, got, want)
		}
	}
}

func TestPodcastConversionFailureCancelsAndJoinsUploads(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		chunks, _ := podcastAudioChunks(1800000)
		failed := errors.New("conversion failed")
		started := make(chan struct{})
		joined := false
		_, err := transcribePodcastAudioChunks(t.Context(), chunks, func(_ context.Context, c podcastAudioChunk) error {
			if c.CoreStartMS == 1200000 {
				<-started
				return failed
			}
			return nil
		}, func(ctx context.Context, _, language string) (openrouter.TranscriptionResult, error) {
			if language == "" {
				return openrouter.TranscriptionResult{Language: "English"}, nil
			}
			close(started)
			<-ctx.Done()
			joined = true
			return openrouter.TranscriptionResult{}, ctx.Err()
		})
		if !errors.Is(err, failed) || !joined {
			t.Fatalf("conversion: %v, upload joined: %v", err, joined)
		}
	})
}

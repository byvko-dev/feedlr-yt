package logic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/cufee/feedlr-yt/internal/api/openrouter"
	"github.com/cufee/feedlr-yt/internal/database"
	"github.com/matryer/is"
)

type progressiveTestRequest struct {
	Windows []struct {
		ID   int    `json:"window_id"`
		Core [2]int `json:"core"`
		Cues []struct{ I int }
	}
}

func progressiveTestResponse(input string, cues []transcriptCue, spans ...[2]int) (openrouter.Result, error) {
	var answers []map[string]any
	for _, span := range spans {
		answers = append(answers, segmentTestAnswer(cues, span[0], span[1], "sponsor"))
	}
	return progressiveTestResponseWithSegments(input, answers...)
}

func progressiveTestResponseWithSegments(input string, candidates ...map[string]any) (openrouter.Result, error) {
	var req progressiveTestRequest
	if err := json.Unmarshal([]byte(input), &req); err != nil {
		return openrouter.Result{}, err
	}
	var answers []any
	for _, w := range req.Windows {
		segments := []map[string]any{}
		for _, s := range candidates {
			if s["start_cue"].(int) <= w.Core[1] && s["end_cue"].(int) >= w.Core[0] {
				segments = append(segments, s)
			}
		}
		answers = append(answers, map[string]any{"window_id": w.ID, "reviewed": true, "need_left": false, "need_right": false, "segments": segments})
	}
	slices.Reverse(answers) // Providers need not return decisions in request order.
	body, err := json.Marshal(map[string]any{"windows": answers})
	return openrouter.Result{Content: string(body)}, err
}

func editorialCues(count int) []transcriptCue {
	texts := make([]string, count)
	for i := range texts {
		texts[i] = fmt.Sprintf("Editorial sentence %d.", i)
	}
	return segmentTestCues(texts...)
}

func TestProgressiveDetectionWindowsCoverOnlyOwnedCore(t *testing.T) {
	check := is.New(t)
	cues := editorialCues(180)
	cues[60].StartMS, cues[60].EndMS = 599000, 601000 // Exactly on the midpoint boundary.
	d := segmentDetector{cues: cues, progressive: &podcastScanInput{CoreIndex: 1, FirstChunk: 0, LastChunk: 2, TotalChunks: 3, DurationMS: 1800000}}
	requests := make(chan progressiveTestRequest, 8)
	d.client = segmentCompleteFunc(func(_ context.Context, _ string, input string, _ openrouter.CompletionOptions) (openrouter.Result, error) {
		var req progressiveTestRequest
		if err := json.Unmarshal([]byte(input), &req); err != nil {
			return openrouter.Result{}, err
		}
		requests <- req
		return progressiveTestResponseWithSegments(input)
	})
	got, err := d.detect(t.Context())
	check.NoErr(err)
	check.Equal(len(got), 0)
	check.Equal(len(requests), 2)
	close(requests)
	var coverage [180]int
	var left, right bool
	for req := range requests {
		check.True(len(req.Windows) <= 4)
		for _, w := range req.Windows {
			for i := w.Core[0]; i <= w.Core[1]; i++ {
				coverage[i]++
			}
			left = left || w.Cues[0].I < 60
			right = right || w.Cues[len(w.Cues)-1].I >= 120
		}
	}
	check.True(left && right)
	for i, count := range coverage {
		want := 0
		if i >= 60 && i < 120 {
			want = 1
		}
		if count != want {
			t.Errorf("cue %d covered %d times, want %d", i, count, want)
		}
	}
}

func TestProgressiveDetectionTemporaryEdges(t *testing.T) {
	cues := segmentTestCues("Setup.", "Acme storage.", "Buy Acme storage today.", "Visit Acme.", "Closing.")
	for i := range cues {
		cues[i].StartMS += podcastChunkMS
		cues[i].EndMS += podcastChunkMS
	}
	for _, tc := range []struct {
		name        string
		spans       [][2]int
		left, right bool
	}{
		{"discovery left", [][2]int{{0, 2}}, true, false},
		{"discovery right", [][2]int{{2, 4}}, false, true},
		{"discovery both", [][2]int{{0, 4}}, true, true},
		{"confirmation left", [][2]int{{2, 2}, {0, 2}}, true, false},
		{"confirmation right", [][2]int{{2, 2}, {2, 4}}, false, true},
		{"boundary left", [][2]int{{2, 2}, {1, 3}, {0, 3}}, true, false},
		{"boundary right", [][2]int{{2, 2}, {1, 3}, {1, 4}}, false, true},
		{"requested left", nil, true, false}, {"requested right", nil, false, true}, {"requested both", nil, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := segmentDetector{cues: cues, progressive: &podcastScanInput{CoreIndex: 1, FirstChunk: 1, LastChunk: 1, TotalChunks: 3, DurationMS: 1800000}}
			d.client = segmentCompleteFunc(func(_ context.Context, _ string, input string, _ openrouter.CompletionOptions) (openrouter.Result, error) {
				if !strings.Contains(input, `"context_start_is_episode_start":false`) || !strings.Contains(input, `"context_end_is_episode_end":false`) {
					t.Error("temporary edges marked as final")
				}
				if tc.spans == nil {
					return openrouter.Result{Content: fmt.Sprintf(`{"windows":[{"window_id":0,"reviewed":true,"need_left":%t,"need_right":%t,"segments":[]}]}`, tc.left, tc.right)}, nil
				}
				i := int(d.calls.Load()) - 1
				if i >= len(tc.spans) {
					return openrouter.Result{}, errors.New("unexpected retry")
				}
				return progressiveTestResponse(input, cues, tc.spans[i])
			})
			d.confirmed = func([]database.PodcastSegment, groundedSegment) error {
				t.Error("published unresolved candidate")
				return nil
			}
			got, err := d.detect(t.Context())
			var deferred *podcastContextDeferred
			if !errors.As(err, &deferred) || deferred.Left != tc.left || deferred.Right != tc.right || len(got) != 0 || int(d.calls.Load()) != max(1, len(tc.spans)) {
				t.Fatalf("deferred=%+v got=%v err=%v calls=%d", deferred, got, err, d.calls.Load())
			}
		})
	}
}

func TestProgressiveDetectionDurationAndGrounding(t *testing.T) {
	for _, tc := range []struct {
		name, category string
		durations      []int
		want           int
	}{
		{"intro at limit", "intro", []int{60000}, 1},
		{"intro too long", "intro", []int{60001}, 0},
		{"merged intro at limit", "intro", []int{20000, 40000}, 1},
		{"merged intro too long", "intro", []int{20000, 40001}, 0},
		{"four minute sponsor", "sponsor", []int{120000, 120000}, 1},
		{"short sponsor", "sponsor", []int{1499}, 0},
		{"brief interaction", "interaction", []int{1499}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			check := is.New(t)
			cues := editorialCues(len(tc.durations))
			var answers []map[string]any
			end := 0
			for i, duration := range tc.durations {
				cues[i].StartMS, cues[i].EndMS = end, end+duration
				end += duration
				answers = append(answers, segmentTestAnswer(cues, i, i, tc.category))
			}
			d := segmentDetector{cues: cues, progressive: &podcastScanInput{TotalChunks: 1, DurationMS: end}}
			d.client = segmentCompleteFunc(func(_ context.Context, _ string, input string, _ openrouter.CompletionOptions) (openrouter.Result, error) {
				if !strings.Contains(input, `"context_start_is_episode_start":true`) || !strings.Contains(input, `"context_end_is_episode_end":true`) {
					t.Error("known episode ends hidden")
				}
				return progressiveTestResponseWithSegments(input, answers...)
			})
			got, err := d.detect(t.Context())
			check.NoErr(err)
			check.Equal(len(got), tc.want)
			if tc.want != 0 {
				check.True(got[0].Category == tc.category && got[0].StartMS == 0 && got[0].EndMS == end)
				check.True(got[0].StartText == cues[0].Text && got[0].EndText == cues[len(cues)-1].Text)
			}
		})
	}
}

func TestProgressiveDetectionPublishesNonSponsorsWhileDiscoveryRemainsBlocked(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		check := is.New(t)
		cues := editorialCues(60)
		cues[1].Text, cues[2].Text = "Subscribe to the show.", "Buy Acme storage today."
		d := segmentDetector{cues: cues}
		discovery, confirmation := make(chan struct{}), make(chan struct{})
		var confirming bool
		d.client = segmentCompleteFunc(func(_ context.Context, prompt, input string, _ openrouter.CompletionOptions) (openrouter.Result, error) {
			if strings.HasPrefix(prompt, segmentConfirmationPrompt) {
				confirming = true
				<-confirmation
				return progressiveTestResponse(input, cues, [2]int{2, 2})
			}
			var req progressiveTestRequest
			if err := json.Unmarshal([]byte(input), &req); err != nil {
				return openrouter.Result{}, err
			}
			if len(req.Windows) == 1 {
				<-discovery
			}
			return progressiveTestResponseWithSegments(input, segmentTestAnswer(cues, 1, 1, "interaction"), segmentTestAnswer(cues, 2, 2, "sponsor"))
		})
		var published, got []database.PodcastSegment
		d.confirmed = func(s []database.PodcastSegment, _ groundedSegment) error {
			published = append(published, s...)
			return nil
		}
		var err error
		go func() { got, err = d.detect(t.Context()) }()
		synctest.Wait()
		if confirming || len(published) != 1 || published[0].Category != "interaction" {
			t.Errorf("early publication: %+v, confirming=%t", published, confirming)
		}
		close(discovery)
		synctest.Wait()
		if !confirming || len(published) != 1 {
			t.Errorf("confirmation: %+v, confirming=%t", published, confirming)
		}
		close(confirmation)
		synctest.Wait()
		check.NoErr(err)
		check.Equal(got, published)
		check.True(len(got) == 2 && got[1].Category == "sponsor")
	})
}

func TestProgressiveDetectionInvalidPackFallbackRunsConcurrentlyWithinLimiter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		check := is.New(t)
		var budget atomic.Int32
		d := segmentDetector{cues: editorialCues(48), limiter: make(chan struct{}, 2), sharedCalls: &budget}
		entered := make(chan int, 8)
		release := make(chan struct{})
		d.client = segmentCompleteFunc(func(_ context.Context, _ string, input string, opts openrouter.CompletionOptions) (openrouter.Result, error) {
			var req progressiveTestRequest
			if err := json.Unmarshal([]byte(input), &req); err != nil {
				return openrouter.Result{}, err
			}
			if len(req.Windows) != 1 {
				return openrouter.Result{Content: `{"windows":[]}`}, nil
			}
			if opts.ReasoningEffort != "high" {
				t.Errorf("fallback effort: %s", opts.ReasoningEffort)
			}
			entered <- req.Windows[0].ID
			<-release
			return progressiveTestResponseWithSegments(input)
		})
		var got []database.PodcastSegment
		var err error
		go func() { got, err = d.detect(t.Context()) }()
		synctest.Wait()
		blocked := len(entered)
		close(release)
		synctest.Wait()
		check.NoErr(err)
		check.Equal(blocked, 2)
		check.Equal(len(got), 0)
		check.Equal(budget.Load(), int32(6)) // One packed review, one repair, four individual windows.
		close(entered)
		var ids []int
		for id := range entered {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		check.Equal(ids, []int{0, 12, 24, 36})
	})
}

func TestProgressiveDetectionSharedLimitsAndCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		check := is.New(t)
		var calls, budget atomic.Int32
		budget.Store(segmentMaxCalls - 4)
		limiter := make(chan struct{}, 2)
		release := make(chan struct{})
		review := func(ctx context.Context) error {
			d := segmentDetector{cues: segmentTestCues("Editorial."), limiter: limiter, sharedCalls: &budget}
			d.client = segmentCompleteFunc(func(_ context.Context, _ string, input string, _ openrouter.CompletionOptions) (openrouter.Result, error) {
				calls.Add(1)
				<-release
				return progressiveTestResponseWithSegments(input)
			})
			_, err := d.review(ctx, d.windows(), segmentDiscoveryPrompt, "medium", false, 0)
			return err
		}
		results := make(chan error, 3)
		for range 3 {
			go func() { results <- review(t.Context()) }()
		}
		synctest.Wait()
		ctx, cancel := context.WithCancel(t.Context())
		var canceled error
		go func() { canceled = review(ctx) }()
		synctest.Wait()
		cancel()
		synctest.Wait()
		blocked := calls.Load()
		close(release)
		synctest.Wait()
		check.Equal(blocked, int32(2))
		check.True(errors.Is(canceled, context.Canceled))
		for range 3 {
			check.NoErr(<-results)
		}
		check.Equal(len(limiter), 0)
		if err := review(t.Context()); err == nil || !strings.Contains(err.Error(), "request limit") {
			t.Fatalf("budget exhausted: %v", err)
		}
		check.Equal(calls.Load(), int32(3))
	})
}

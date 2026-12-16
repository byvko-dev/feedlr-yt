package logic

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/cufee/feedlr-yt/internal/api/openrouter"
	"github.com/cufee/feedlr-yt/internal/database"
	"github.com/matryer/is"
)

type segmentCompleteFunc func(context.Context, string, string, openrouter.CompletionOptions) (openrouter.Result, error)

func (f segmentCompleteFunc) CompleteWithOptions(ctx context.Context, prompt, input string, options openrouter.CompletionOptions) (openrouter.Result, error) {
	return f(ctx, prompt, input, options)
}

func segmentTestCues(texts ...string) []transcriptCue {
	cues := make([]transcriptCue, len(texts))
	for i, text := range texts {
		cues[i] = transcriptCue{i, i * 10000, (i + 1) * 10000, text}
	}
	return cues
}

func segmentTestAnswer(cues []transcriptCue, a, b int, category string) map[string]any {
	return map[string]any{
		"category": category, "start_cue": a, "end_cue": b, "start_quote": cues[a].Text, "end_quote": cues[b].Text,
		"brand": "Acme", "reason": "Dedicated commercial", "evidence": []any{map[string]any{"cue_id": a, "quote": cues[a].Text}},
	}
}

func segmentTestResponse(id int, segments ...map[string]any) openrouter.Result {
	if segments == nil {
		segments = []map[string]any{}
	}
	body, _ := json.Marshal(map[string]any{"windows": []any{map[string]any{"window_id": id, "reviewed": true, "need_left": false, "need_right": false, "segments": segments}}})
	return openrouter.Result{Content: string(body)}
}

func TestSegmentGroundingRejectsWrongCues(t *testing.T) {
	cues := segmentTestCues("An introduction.", "Today we discuss storage. Buy Acme storage today.", "Visit Acme. Visit Acme. Back to the interview.")
	d := segmentDetector{cues: cues}
	windows := []segmentWindow{d.window(1, 2, 30000)}
	valid := segmentTestAnswer(cues, 1, 2, "sponsor")
	valid["start_quote"], valid["end_quote"] = "Buy Acme storage today.", "Visit Acme. Visit Acme."
	valid["evidence"] = []any{map[string]any{"cue_id": 1, "quote": valid["start_quote"]}}
	_, err := d.decode(segmentTestResponse(1, valid).Content, windows, true)
	is.New(t).NoErr(err)
	for name, patch := range map[string]map[string]any{
		"missing cue": {"start_cue": nil}, "wrong cue": {"start_cue": 0}, "out of context": {"end_cue": 3},
		"outside core":    segmentTestAnswer(cues, 0, 0, "sponsor"),
		"ambiguous quote": {"end_quote": "Visit Acme."}, "invented quote": {"end_quote": "Try us today."},
		"missing evidence": {"evidence": nil}, "wrong category": {"category": "interaction"},
		"evidence outside span": {"evidence": []any{map[string]any{"cue_id": 1, "quote": "Today we discuss storage."}}},
	} {
		t.Run(name, func(t *testing.T) {
			answer := maps.Clone(valid)
			maps.Copy(answer, patch)
			if _, err := d.decode(segmentTestResponse(1, answer).Content, windows, true); err == nil {
				t.Errorf("accepted %v", answer)
			}
		})
	}
}

func TestSupportedInteriorsKeepMixedCuesAndGapsAudible(t *testing.T) {
	cues := segmentTestCues("Editorial. An ad begins.", "First commercial sentence.", "Unrelated editorial discussion.", "Second commercial sentence.", "The ad ends. Editorial resumes.")
	first, last := segmentTestAnswer(cues, 0, 1, "sponsor"), segmentTestAnswer(cues, 3, 4, "sponsor")
	first["start_quote"], last["end_quote"] = "An ad begins.", "The ad ends."
	first["evidence"] = []any{map[string]any{"cue_id": 1, "quote": cues[1].Text}}
	d := segmentDetector{cues: cues}
	d.client = segmentCompleteFunc(func(_ context.Context, _ string, input string, _ openrouter.CompletionOptions) (openrouter.Result, error) {
		return progressiveTestResponseWithSegments(input, first, last, segmentTestAnswer(cues, 1, 1, "sponsor"))
	})
	got, err := d.detect(t.Context())
	if err != nil || len(got) != 2 || got[0].StartMS != 10000 || got[0].EndMS != 20000 || got[1].StartMS != 30000 || got[1].EndMS != 40000 {
		t.Fatalf("mixed boundaries or gap consumed: %+v %v", got, err)
	}
}

func TestIndependentSponsorConfirmationCanReject(t *testing.T) {
	cues := segmentTestCues("Try our free project.", "Please subscribe to the show.")
	d := segmentDetector{cues: cues, notes: `["Acme"]`}
	d.client = segmentCompleteFunc(func(_ context.Context, prompt, input string, options openrouter.CompletionOptions) (openrouter.Result, error) {
		if strings.HasPrefix(prompt, segmentDiscoveryPrompt) {
			return segmentTestResponse(0, segmentTestAnswer(cues, 0, 0, "sponsor"), segmentTestAnswer(cues, 1, 1, "interaction")), nil
		}
		if !strings.HasPrefix(prompt, segmentConfirmationPrompt) || options.ReasoningEffort != "high" || strings.Contains(input, "Acme") || strings.Contains(input, "candidate") {
			return openrouter.Result{}, errors.New("biased confirmation")
		}
		return segmentTestResponse(0), nil
	})
	var published []database.PodcastSegment
	d.confirmed = func(s []database.PodcastSegment, span groundedSegment) error {
		if span.category != "interaction" {
			t.Errorf("rejected proposal reached confirmed: %+v", span)
		}
		published = append(published, s...)
		return nil
	}
	got, err := d.detect(t.Context())
	if err != nil || d.calls.Load() != 2 || len(got) != 1 || got[0].Category != "interaction" || !slices.Equal(got, published) {
		t.Fatalf("got=%+v published=%+v err=%v", got, published, err)
	}
}

func TestSelectiveBoundaryReview(t *testing.T) {
	cues := segmentTestCues("The interview starts.", "Imagine a fictional office.", "Acme makes storage simple.", "And the fictional team rejoiced.", "Our guest returns.")
	for _, tc := range []struct {
		name              string
		calls, start, end int
	}{
		{"already supported", 2, 1, 3}, {"recover", 3, 1, 3}, {"reject", 3, -1, -1}, {"unavailable", 3, 2, 2}, {"widen", 3, 1, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := segmentDetector{cues: cues}
			d.client = segmentCompleteFunc(func(_ context.Context, prompt, input string, _ openrouter.CompletionOptions) (openrouter.Result, error) {
				switch strings.TrimSuffix(prompt, segmentResponsePrompt) {
				case segmentDiscoveryPrompt:
					if tc.name != "already supported" {
						return progressiveTestResponse(input, cues, [2]int{2, 2})
					}
				case segmentConfirmationPrompt:
				case segmentBoundaryReviewPrompt:
					switch tc.name {
					case "unavailable":
						return openrouter.Result{}, errors.New("provider unavailable")
					case "reject":
						return progressiveTestResponseWithSegments(input)
					case "widen":
						return progressiveTestResponse(input, cues, [2]int{0, 4})
					}
				default:
					return openrouter.Result{}, errors.New("unexpected prompt")
				}
				return progressiveTestResponse(input, cues, [2]int{1, 3})
			})
			var published []database.PodcastSegment
			d.confirmed = func(s []database.PodcastSegment, _ groundedSegment) error {
				if int(d.calls.Load()) != tc.calls {
					t.Error("published before review")
				}
				published = append(published, s...)
				return nil
			}
			got, err := d.detect(t.Context())
			check := is.New(t)
			check.NoErr(err)
			check.Equal(int(d.calls.Load()), tc.calls)
			check.True(slices.Equal(got, published))
			if tc.start < 0 {
				check.Equal(len(got), 0)
			} else {
				check.True(len(got) == 1 && got[0].StartCue == tc.start && got[0].EndCue == tc.end)
			}
		})
	}
}

func TestWindowDecisionsMustBeComplete(t *testing.T) {
	d := segmentDetector{cues: editorialCues(13)}
	const first = `{"window_id":0,"reviewed":true,"need_left":false,"need_right":false,"segments":[]}`
	for _, second := range []string{first, `{"window_id":12,"reviewed":true,"need_left":false,"need_right":false}`, strings.Replace(first, `"window_id":0`, `"window_id":99`, 1)} {
		if _, err := d.decode(`{"windows":[`+first+`,`+second+`]}`, d.windows(), false); err == nil {
			t.Errorf("accepted invalid second decision: %s", second)
		}
	}
}

func TestContextExpansionAndRepair(t *testing.T) {
	cues := segmentTestCues("An editorial opening.", "A fictional setup.", "Acme solves your storage problems.", "The closing callback.", "Editorial again.")
	d := segmentDetector{cues: cues}
	d.client = segmentCompleteFunc(func(_ context.Context, _ string, input string, _ openrouter.CompletionOptions) (openrouter.Result, error) {
		if d.calls.Load() == 1 {
			return openrouter.Result{Content: `{"windows":[{"window_id":2,"reviewed":true,"need_left":true,"need_right":true,"segments":[]}]}`}, nil
		}
		if !strings.Contains(input, `"core":[2,2]`) || !strings.Contains(input, "fictional setup") || !strings.Contains(input, "closing callback") {
			t.Error("expansion lost core or context")
		}
		if d.calls.Load() == 2 {
			bad := segmentTestAnswer(cues, 1, 3, "sponsor")
			bad["start_quote"] = "Invented words"
			return segmentTestResponse(2, bad), nil
		}
		if !strings.Contains(input, "validation_feedback") || !strings.Contains(input, "Invented words") {
			t.Error("missing repair feedback")
		}
		return segmentTestResponse(2, segmentTestAnswer(cues, 1, 3, "sponsor")), nil
	})
	got, err := d.review(t.Context(), []segmentWindow{d.window(2, 2, 0)}, segmentDiscoveryPrompt, "medium", false, 0)
	if err != nil || d.calls.Load() != 3 || len(got) != 1 || got[0].start.cue != 1 || got[0].end.cue != 3 {
		t.Fatalf("expansion: %+v %v", got, err)
	}
}

func TestContextExpansionAndRequestLimits(t *testing.T) {
	for _, tc := range []struct {
		cues  int
		calls int32
	}{{1, 1}, {60, 4}} {
		d := segmentDetector{cues: editorialCues(tc.cues)}
		d.client = segmentCompleteFunc(func(context.Context, string, string, openrouter.CompletionOptions) (openrouter.Result, error) {
			return openrouter.Result{Content: `{"windows":[{"window_id":0,"reviewed":true,"need_left":false,"need_right":true,"segments":[]}]}`}, nil
		})
		_, err := d.review(t.Context(), d.windows()[:1], segmentDiscoveryPrompt, "medium", false, 0)
		if err == nil || d.calls.Load() != tc.calls {
			t.Errorf("%d cues: calls=%d err=%v", tc.cues, d.calls.Load(), err)
		}
	}
}

func TestMergeSegmentsPreservesEndpointsAndGaps(t *testing.T) {
	got := mergePodcastSegments([]database.PodcastSegment{
		{Category: "sponsor", Brand: "Acme", StartMS: 0, EndMS: 20000, EndCue: 1, EndText: "first end"},
		{Category: "interaction", StartMS: 5000, EndMS: 7000},
		{Category: "sponsor", Brand: "Acme", StartMS: 10000, EndMS: 30000, StartCue: 1, EndCue: 2, EndText: "last end"},
		{Category: "sponsor", Brand: "Other", StartMS: 30000, EndMS: 40000},
		{Category: "sponsor", Brand: "Acme", StartMS: 40000, EndMS: 50000},
	})
	if len(got) != 4 || got[0].EndMS != 30000 || got[0].EndCue != 2 || got[0].EndText != "last end" || got[1].Category != "interaction" || got[2].Brand != "Other" || got[3].StartMS != 40000 {
		t.Fatalf("invalid merge: %+v", got)
	}
}

package logic

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cufee/feedlr-yt/internal/api/openrouter"
	"github.com/cufee/feedlr-yt/internal/database"
	"github.com/matryer/is"
)

func progressiveFixtureChunks(t *testing.T, count int) ([]podcastTranscriptChunk, database.PodcastTranscriptContent) {
	t.Helper()
	cues := make([]transcriptCue, count)
	for i := range cues {
		cues[i] = transcriptCue{i, i*podcastChunkMS + 2000, i*podcastChunkMS + 4000, fmt.Sprintf("Use Acme offer %d today.", i)}
	}
	encoded, _ := json.Marshal(cues)
	content := database.PodcastTranscriptContent{Source: "generated", SourceURL: "https://example.test/audio", Model: openrouter.TranscriptionModel, DurationMS: count * podcastChunkMS, CuesJSON: encoded, UsageJSON: []byte("{}"), InputJSON: []byte(`{"audio_sha256":"fixture"}`)}
	var chunks []podcastTranscriptChunk
	err := emitPodcastTranscriptChunks(content, cues, func(c podcastTranscriptChunk) error { chunks = append(chunks, c); return nil })
	is.New(t).NoErr(err)
	return chunks, content
}

func progressiveClaim(t *testing.T, l *Library) database.PodcastProcessingJob {
	t.Helper()
	check, ctx := is.New(t), t.Context()
	queued, err := l.DB.EnqueuePodcastProcessingJob(ctx, "episode", podcastEpisode(t, l).jobKey, l.Podcasts.model, podcastSegmentsPromptVersion)
	check.NoErr(err)
	check.True(queued.Status == "pending" && queued.Token == "" && queued.Error == "")
	job, ok, err := l.DB.ClaimPodcastProcessingJob(ctx, "test", podcastJobLease)
	check.NoErr(err)
	check.True(ok && job.ID == queued.ID)
	return job
}

func publishOwnedSponsor(in podcastScanInput, publish func(podcastScanPiece) error) ([]podcastScanPiece, error) {
	for i, c := range in.Cues {
		if in.owns(c) {
			s := database.PodcastSegment{Category: "sponsor", Brand: "Acme", Reason: "Commercial", StartMS: c.StartMS, EndMS: c.EndMS, StartCue: i, EndCue: i, StartText: c.Text, EndText: c.Text}
			piece := podcastScanPiece{Segments: []database.PodcastSegment{s}, FirstChunk: in.CoreIndex, LastChunk: in.CoreIndex}
			return []podcastScanPiece{piece}, publish(piece)
		}
	}
	return nil, errors.New("provider called for silent core")
}

func TestProgressivePieceValidationRequiresCompleteDependencies(t *testing.T) {
	check := is.New(t)
	in := podcastScanInput{CoreIndex: 1, LastChunk: 2, TotalChunks: 3, DurationMS: 3 * podcastChunkMS}
	for _, tc := range []struct {
		name                    string
		start, end, first, last int
	}{
		{"left neighbor", podcastChunkMS, podcastChunkMS + 2000, 0, 1},
		{"right neighbor", 2*podcastChunkMS - 2000, 2 * podcastChunkMS, 1, 2},
	} {
		in.Cues = []transcriptCue{{0, tc.start, tc.end, "Buy Acme."}}
		pieces, err := publishOwnedSponsor(in, func(podcastScanPiece) error { return nil })
		check.NoErr(err)
		if validatePodcastPieces(pieces, in) == nil {
			t.Errorf("accepted cached segment without %s", tc.name)
		}
		pieces[0].FirstChunk, pieces[0].LastChunk = tc.first, tc.last
		check.NoErr(validatePodcastPieces(pieces, in))
	}
	in.CoreIndex, in.Cues = 0, segmentTestCues("Opening credits.")
	pieces, err := publishOwnedSponsor(in, func(podcastScanPiece) error { return nil })
	check.NoErr(err)
	pieces[0].Segments[0].Category = "intro"
	check.True(validatePodcastPieces(pieces, in) != nil) // Intro must await its core.
	pieces[0].AwaitCore = true
	check.NoErr(validatePodcastPieces(pieces, in))
	check.True(validatePodcastPieces([]podcastScanPiece{{FirstChunk: 1, LastChunk: 2}}, in) != nil) // Excludes own core even without skips.
}

// A buffered producer callback can return before the event loop processes it.
// Observe the committed snapshot instead, while the next result is still held.
type podcastPublication struct {
	database.Client
	first chan struct{}
}

func (db *podcastPublication) PublishPodcastSegmentAnalysis(ctx context.Context, job, token, analysis string, segments []database.PodcastSegment) (bool, error) {
	ok, err := db.Client.PublishPodcastSegmentAnalysis(ctx, job, token, analysis, segments)
	if ok && db.first != nil {
		close(db.first)
		db.first = nil
	}
	return ok, err
}

func runUntilPodcastSignal(t *testing.T, p *podcastProcessor, signal <-chan struct{}, release chan struct{}, inspect func()) {
	t.Helper()
	job := progressiveClaim(t, p.Library)
	done := make(chan struct{})
	go func() { defer close(done); p.run(job) }()
	defer func() {
		close(release)
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("worker did not finish after release")
		}
	}()
	select {
	case <-signal:
		inspect()
	case <-done:
		t.Fatal("worker finished before publishing progress")
	case <-time.After(10 * time.Second):
		t.Fatal("worker did not publish progress")
	}
}

func TestProgressivePublishesBeforeFullTranscriptWithNeighborGates(t *testing.T) {
	check := is.New(t)
	l := podcastLogicFixture(t)
	chunks, content := progressiveFixtureChunks(t, 4)
	committed, release := make(chan struct{}), make(chan struct{})
	l.DB = &podcastPublication{l.DB, committed}
	var calls atomic.Int32
	p := podcastProcessor{Library: l}
	p.generateChunks = func(ctx context.Context, _ database.Client, _ podcastInput, ready func(podcastTranscriptChunk) error) (database.PodcastTranscriptContent, error) {
		// The last chunk is already available, but chunk 2 is missing.
		for _, i := range []int{0, 3, 1} {
			if err := ready(chunks[i]); err != nil {
				return content, err
			}
		}
		<-release
		return content, ready(chunks[2])
	}
	p.scanChunk = func(_ context.Context, in podcastScanInput, _, _ string, publish func(podcastScanPiece) error) ([]podcastScanPiece, error) {
		calls.Add(1)
		if in.FirstChunk != max(0, in.CoreIndex-1) || in.LastChunk != min(3, in.CoreIndex+1) || len(in.Cues) != in.LastChunk-in.FirstChunk+1 {
			t.Errorf("incomplete context: %+v", in)
		}
		return publishOwnedSponsor(in, publish)
	}
	runUntilPodcastSignal(t, &p, committed, release, func() {
		s := podcastStatus(t, l, "running")
		check.True(!s.TranscriptReady && s.Source == "generated" && s.Phase == "scanning" && s.DurationMS == 2400000)
		check.Equal(calls.Load(), int32(1))
		check.True(len(s.Segments) == 1 && s.Segments[0].StartMS == 2000)
		_, err := l.DB.GetPodcastTranscriptContent(t.Context(), "episode", podcastEpisode(t, l).transcriptKey)
		check.True(errors.Is(err, sql.ErrNoRows))
	})
	s := podcastStatus(t, l, "ready")
	check.True(s.TranscriptReady && len(s.Segments) == 4)
	check.Equal(calls.Load(), int32(4))
	for i, segment := range s.Segments {
		check.Equal(segment.StartMS, chunks[i].Cues[0].StartMS)
	}
}

func TestProgressiveDeferredPublication(t *testing.T) {
	for _, tc := range []struct {
		name     string
		cues     []transcriptCue
		duration int
	}{
		{"cross-core sponsor", []transcriptCue{{0, 590000, 599900, "Buy Acme."}, {1, 600100, 610000, "Save today."}}, 1200000},
		{"adjacent intros", []transcriptCue{{0, 1000, 41000, "Opening passage."}, {1, 41000, 81000, "Second passage."}}, 600000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			check := is.New(t)
			l := podcastLogicFixture(t)
			committed, release := make(chan struct{}), make(chan struct{})
			l.DB = &podcastPublication{l.DB, committed}
			_, content := progressiveFixtureChunks(t, 1)
			content.DurationMS = tc.duration
			content.CuesJSON, _ = json.Marshal(tc.cues)
			p := podcastProcessor{Library: l, generate: func(context.Context, database.Client, podcastInput) (database.PodcastTranscriptContent, error) {
				return content, nil
			}}
			p.scanChunk = func(ctx context.Context, in podcastScanInput, _, _ string, publish func(podcastScanPiece) error) ([]podcastScanPiece, error) {
				d := segmentDetector{cues: in.Cues, progressive: &in}
				d.client = segmentCompleteFunc(func(_ context.Context, _ string, input string, _ openrouter.CompletionOptions) (openrouter.Result, error) {
					if tc.name == "adjacent intros" {
						return progressiveTestResponseWithSegments(input, segmentTestAnswer(tc.cues, 0, 0, "intro"), segmentTestAnswer(tc.cues, 1, 1, "intro"))
					}
					if in.CoreIndex == 1 {
						<-release
					}
					return progressiveTestResponse(input, tc.cues, [2]int{0, 1})
				})
				return detectPodcastChunk(ctx, &d, in, func(piece podcastScanPiece) error {
					if piece.AwaitCore && piece.Segments[0].StartCue == 1 {
						<-release
					}
					return publish(piece)
				})
			}
			runUntilPodcastSignal(t, &p, committed, release, func() {
				s := podcastStatus(t, l, "running")
				check.True(s.TranscriptReady && len(s.Segments) == 0)
			})
			s := podcastStatus(t, l, "ready")
			if tc.name == "adjacent intros" {
				check.Equal(len(s.Segments), 0)
				return
			}
			check.Equal(len(s.Segments), 2)
			check.Equal(s.Segments[0].EndMS, 599900)
			check.Equal(s.Segments[1].StartMS, 600100)
		})
	}
}

func TestProgressiveExpandsBeyondNeighborsAndRetriesOnlyFailedCore(t *testing.T) {
	check := is.New(t)
	l := podcastLogicFixture(t)
	_, content := progressiveFixtureChunks(t, 4)
	var generated, extracted int
	var calls [4]atomic.Int32
	p := podcastProcessor{Library: l, generate: func(context.Context, database.Client, podcastInput) (database.PodcastTranscriptContent, error) {
		generated++
		return content, nil
	}, extractSponsors: func(context.Context, string) string { extracted++; return `["Acme"]` }}
	p.scanChunk = func(_ context.Context, in podcastScanInput, notes, _ string, publish func(podcastScanPiece) error) ([]podcastScanPiece, error) {
		n := calls[in.CoreIndex].Add(1)
		if notes != `["Acme"]` {
			t.Errorf("sponsor hints: %s", notes)
		}
		if in.CoreIndex == 1 && in.LastChunk == 2 {
			return nil, &podcastContextDeferred{Right: true}
		}
		if in.CoreIndex == 1 && in.LastChunk != 3 {
			t.Errorf("expanded context ends at %d", in.LastChunk)
		}
		if in.CoreIndex == 2 && n == 1 {
			return nil, errors.New("invalid provider output")
		}
		return publishOwnedSponsor(in, publish)
	}
	p.run(progressiveClaim(t, l))
	s := podcastStatus(t, l, "failed")
	check.True(s.TranscriptReady && s.Error == "model_output_invalid")
	check.Equal(len(s.Segments), 3)
	for i, want := range []int{2000, 602000, 1802000} {
		check.Equal(s.Segments[i].StartMS, want)
	}
	p.run(progressiveClaim(t, l))
	s = podcastStatus(t, l, "ready")
	check.Equal(len(s.Segments), 4)
	check.True(s.Error == "" && generated == 1 && extracted == 1)
	for i, want := range []int32{1, 2, 2, 1} {
		check.Equal(calls[i].Load(), want)
	}
}

func TestProgressiveNegativeScanCache(t *testing.T) {
	check := is.New(t)
	l := podcastLogicFixture(t)
	source := podcastEpisode(t, l)
	chunks, _ := progressiveFixtureChunks(t, 3)
	var calls int
	p := podcastProcessor{Library: l, scanChunk: func(context.Context, podcastScanInput, string, string, func(podcastScanPiece) error) ([]podcastScanPiece, error) {
		calls++
		return nil, nil
	}}
	run := func(want int) {
		t.Helper()
		in, ok, err := makePodcastScanInput(chunks, []bool{true, true, true}, 1, 0, 2)
		check.NoErr(err)
		check.True(ok)
		for range 2 {
			events := make(chan podcastScanEvent, 2)
			p.scanProgressiveCore(t.Context(), source, in, "[]", events)
			check.Equal(len(events), 1)
			event := <-events
			check.NoErr(event.Err)
			check.True(event.Index == 1 && event.Piece == nil && len(event.Pieces) == 0)
			check.Equal(calls, want)
		}
	}
	run(1)
	chunks[0].Cues[0].Text = "Changed neighbor."
	run(2)
	chunks[1].Cues[0].Text = "Changed core."
	run(3)
	source.video.Description = "New sponsor notes"
	run(4)
	chunks[1].Cues = []transcriptCue{}
	run(4)
}

func TestProgressiveLiveAndCompleteCachedContextsMatchAtOverlapEdges(t *testing.T) {
	check := is.New(t)
	live, content := progressiveFixtureChunks(t, 4)
	results := []openrouter.TranscriptionResult{
		{Segments: []openrouter.TranscriptionSegment{{Start: 599, End: 600, Text: "Previous edge."}}},
		{Segments: []openrouter.TranscriptionSegment{{Start: .5, End: 3, Text: "Boundary phrase."}, {Start: 4, End: 6, Text: "Retained context."}}},
		{Segments: []openrouter.TranscriptionSegment{{Start: 3, End: 5, Text: "Current core."}}},
		{Segments: []openrouter.TranscriptionSegment{{Start: 3, End: 5, Text: "Next context."}}},
	}
	for i := range live {
		live[i].Cues, live[i].Result = nil, results[i]
	}
	cues, err := mergePodcastTranscription(live[0].Chunks, results, content.DurationMS)
	check.NoErr(err)
	var cached []podcastTranscriptChunk
	check.NoErr(emitPodcastTranscriptChunks(content, cues, func(c podcastTranscriptChunk) error { cached = append(cached, c); return nil }))
	for _, chunks := range [][]podcastTranscriptChunk{live, cached} {
		in, ok, err := makePodcastScanInput(chunks, []bool{true, true, true, true}, 2, 1, 3)
		check.NoErr(err)
		check.True(ok)
		check.Equal(in.Cues, []transcriptCue{{0, 602000, 604000, "Retained context."}, {1, 1201000, 1203000, "Current core."}, {2, 1801000, 1803000, "Next context."}})
	}
}

func TestProgressiveCancellationJoinsPreparationAndNotes(t *testing.T) {
	l := podcastLogicFixture(t)
	chunks, content := progressiveFixtureChunks(t, 2)
	job, source := progressiveClaim(t, l), podcastEpisode(t, l)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	committed := make(chan struct{})
	l.DB = &podcastFirstChunk{Client: l.DB, committed: committed}
	started := make(chan struct{}, 2)
	var stopped atomic.Int32
	block := func(ctx context.Context) { started <- struct{}{}; <-ctx.Done(); stopped.Add(1) }
	p := podcastProcessor{Library: l, extractSponsors: func(ctx context.Context, _ string) string { block(ctx); return "[]" }}
	p.generateChunks = func(ctx context.Context, _ database.Client, _ podcastInput, ready func(podcastTranscriptChunk) error) (database.PodcastTranscriptContent, error) {
		if err := ready(chunks[0]); err != nil {
			return content, err
		}
		block(ctx)
		return content, ctx.Err()
	}
	done := make(chan error, 1)
	go func() {
		err := p.processProgressive(ctx, job, source)
		if stopped.Load() != 2 {
			err = fmt.Errorf("returned before worker cleanup: %v", err)
		}
		done <- err
	}()
	for range 2 {
		select {
		case <-started:
		case <-time.After(10 * time.Second):
			t.Fatal("preparation and notes did not start")
		}
	}
	select {
	case <-committed:
	case <-time.After(10 * time.Second):
		t.Fatal("first chunk not recorded")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) || stopped.Load() != 2 {
			t.Fatalf("cancellation: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("worker did not join")
	}
}

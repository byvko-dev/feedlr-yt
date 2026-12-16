package logic

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aarondl/null/v9"
	"github.com/cufee/feedlr-yt/internal/api/openrouter"
	"github.com/cufee/feedlr-yt/internal/database"
	"github.com/cufee/feedlr-yt/internal/database/dbtest"
	"github.com/cufee/feedlr-yt/internal/database/models"
)

func podcastLogicFixture(t *testing.T) *Library {
	t.Helper()
	library, _ := podcastLogicFixtureDatabase(t)
	return library
}

func podcastLogicFixtureDatabase(t *testing.T) (*Library, string) {
	t.Helper()
	path := dbtest.URL(t)
	db, err := database.NewPostgresClient(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := db.UpsertChannel(t.Context(), &models.Channel{ID: "podcast"}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertVideos(t.Context(), &models.Video{ID: "episode", ChannelID: "podcast", Type: "podcast_episode", MediaURL: null.StringFrom("https://example.test/audio"), Duration: 3600}); err != nil {
		t.Fatal(err)
	}
	// Unit processors inject generation. Mark their source freshly validated so
	// cached POST tests do not contact an actual audio host.
	input, err := loadPodcastInput(context.Background(), db, "episode")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SavePodcastSourceValidation(context.Background(), database.PodcastSourceValidation{VideoID: "episode", MetadataKey: input.metadataKey, Fingerprint: "fixture", InputJSON: []byte("{}"), ValidatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	podcasts := NewPodcasts(nil, nil, nil)
	podcasts.transcriptionEnabled = true
	t.Cleanup(podcasts.Close)
	return &Library{DB: db, Podcasts: podcasts}, path
}

func fakeGeneratedContent() database.PodcastTranscriptContent {
	cues, _ := json.Marshal([]transcriptCue{{Index: 0, StartMS: 1000, EndMS: 3000, Text: "Welcome to the episode"}})
	return database.PodcastTranscriptContent{Source: "generated", SourceURL: "https://example.test/audio", Model: openrouter.TranscriptionModel, DurationMS: 3600000, CuesJSON: cues, UsageJSON: []byte(`{"chunks":[{"seconds":3600,"cost":0.03}]}`)}
}

func TestPodcastProvidersAreScopedToLibrary(t *testing.T) {
	t.Setenv("PODCAST_SEGMENTS_MODEL", "cached/model")
	offline := podcastLogicFixture(t)
	online := &Library{DB: offline.DB, Podcasts: NewPodcasts(nil, openrouter.New("test-key", "other/model"), nil)}
	ctx := t.Context()
	input, err := loadPodcastInput(ctx, offline.DB, "episode")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := offline.DB.EnqueuePodcastProcessingJob(ctx, "episode", input.jobKey, "other/model", podcastSegmentsPromptVersion); err != nil {
		t.Fatal(err)
	}
	if status, err := online.GetPodcastSegmentStatus(ctx, "episode"); err != nil || status.Status != database.PodcastSegmentPending {
		t.Fatalf("injected model did not select its job: %+v, %v", status, err)
	}
	if status, err := offline.GetPodcastSegmentStatus(ctx, "episode"); err != nil || status.Status != "idle" {
		t.Fatalf("disabled library read the other model's job: %+v, %v", status, err)
	}
	if status, err := offline.EnsurePodcastSegmentAnalysis(ctx, "episode"); err != nil || status.Error != "provider_disabled" || status.Status != database.PodcastSegmentUnavailable {
		t.Fatalf("disabled library borrowed an AI provider: %+v, %v", status, err)
	}
	if _, err := offline.SearchPodcasts(ctx, "test", 1); !errors.Is(err, ErrPodcastSearchUnavailable) {
		t.Fatalf("missing index: %v", err)
	}
}

func TestPodcastCloseCancelsAndJoinsWorkerAndValidation(t *testing.T) {
	library := podcastLogicFixture(t)
	started := make(chan string, 2)
	var finished atomic.Int32
	transport := podcastChunkCacheTransport(func(r *http.Request) (*http.Response, error) {
		started <- r.Method
		<-r.Context().Done()
		finished.Add(1)
		return nil, r.Context().Err()
	})
	p := NewPodcastsWithTransport(nil, openrouter.New("test-key", "test-model"), nil, transport)
	p.transcriptionEnabled = true
	library.Podcasts = p
	t.Cleanup(p.Close)
	ctx := t.Context()
	input, err := loadPodcastInput(ctx, library.DB, "episode")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := library.EnsurePodcastSegmentAnalysis(ctx, "episode"); err != nil {
		t.Fatal(err)
	}
	library.StartPodcastProcessingWorkers()
	validation := make(chan error, 1)
	go func() {
		_, err := library.revalidatePodcastInput(ctx, input, true)
		validation <- err
	}()
	methods := map[string]bool{http.MethodHead: true, http.MethodGet: true}
	for len(methods) > 0 {
		select {
		case method := <-started:
			delete(methods, method)
		case <-time.After(3 * time.Second):
			t.Fatalf("requests did not start: %v", methods)
		}
	}
	p.Close()
	if finished.Load() != 2 {
		t.Fatal("Close returned before the download and validation stopped")
	}
	if err := <-validation; !errors.Is(err, context.Canceled) {
		t.Fatalf("validation did not stop on shutdown: %v", err)
	}
	if status, err := library.GetPodcastSegmentStatus(ctx, "episode"); err != nil || status.Status != database.PodcastSegmentRunning {
		t.Fatalf("interrupted job should be reclaimable after lease expiry: %+v, %v", status, err)
	}
}

func TestPodcastPublisherFallbackAndCaching(t *testing.T) {
	for _, test := range []struct {
		name, mime, body string
		status           int
		generated        bool
	}{
		{name: "usable publisher", mime: "text/vtt", body: "WEBVTT\n\n00:00:01.000 --> 00:00:03.000\nWelcome", status: 200},
		{name: "missing publisher", generated: true},
		{name: "untimed publisher", mime: "text/plain", body: "Welcome", status: 200, generated: true},
		{name: "fetch failure", mime: "text/vtt", status: 503, generated: true},
		{name: "malformed timing", mime: "text/vtt", body: "00:00:01.000 -->\nWelcome", status: 200, generated: true},
		{name: "out of order", mime: "text/vtt", body: "00:00:03.000 --> 00:00:04.000\nA\n\n00:00:01.000 --> 00:00:02.000\nB", status: 200, generated: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			library := podcastLogicFixture(t)
			db := library.DB
			var downloads atomic.Int32
			host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				downloads.Add(1)
				w.WriteHeader(test.status)
				w.Write([]byte(test.body))
			}))
			defer host.Close()
			if test.mime != "" {
				if err := db.UpsertPodcastTranscript(context.Background(), database.PodcastTranscript{VideoID: "episode", URL: host.URL, MIMEType: test.mime}); err != nil {
					t.Fatal(err)
				}
			}
			input, err := loadPodcastInput(context.Background(), db, "episode")
			if err != nil {
				t.Fatal(err)
			}
			generated := 0
			p := podcastProcessor{Library: library, generate: func(context.Context, database.Client, podcastInput) (database.PodcastTranscriptContent, error) {
				generated++
				return fakeGeneratedContent(), nil
			}}
			content, cues, err := p.prepare(context.Background(), input)
			if err != nil || len(cues) != 1 {
				t.Fatalf("prepare: %v, %+v", err, cues)
			}
			if (content.Source == "generated") != test.generated || generated != boolToInt(test.generated) {
				t.Fatalf("fallback source=%s generated=%d", content.Source, generated)
			}
			before := downloads.Load()
			cached, _, err := p.prepare(context.Background(), input)
			if err != nil || cached.ContentHash != content.ContentHash || downloads.Load() != before || generated != boolToInt(test.generated) {
				t.Fatalf("cache was not reused: %v", err)
			}
			for i := 0; i < 3; i++ {
				status, err := library.GetPodcastSegmentStatus(context.Background(), "episode")
				if err != nil || status.Status != "idle" {
					t.Fatalf("poll status: %+v, %v", status, err)
				}
			}
			if downloads.Load() != before {
				t.Fatal("polling fetched publisher transcript")
			}
		})
	}
}
func boolToInt(value bool) int {
	if value {
		return 1
	}
	return 0
}

func TestPodcastTranscriptionFlagAndInputInvalidation(t *testing.T) {
	library := podcastLogicFixture(t)
	db := library.DB
	input, err := loadPodcastInput(context.Background(), db, "episode")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PODCAST_TRANSCRIPTION_ENABLED", "false")
	library.Podcasts = NewPodcasts(nil, nil, nil)
	p := podcastProcessor{Library: library, generate: func(context.Context, database.Client, podcastInput) (database.PodcastTranscriptContent, error) {
		t.Fatal("disabled flag generated transcript")
		return database.PodcastTranscriptContent{}, nil
	}}
	_, _, err = p.prepare(context.Background(), input)
	var failure *podcastProcessingError
	if !errors.As(err, &failure) || failure.code != "transcription_disabled" {
		t.Fatalf("disabled: %v", err)
	}
	first := input
	v := *input.video
	v.Description = "Updated notes"
	if err = db.UpsertVideos(context.Background(), &v); err != nil {
		t.Fatal(err)
	}
	input, err = loadPodcastInput(context.Background(), db, "episode")
	if err != nil {
		t.Fatal(err)
	}
	if input.transcriptKey != first.transcriptKey || input.jobKey == first.jobKey {
		t.Fatal("notes should invalidate scanning only")
	}
	v.MediaURL = null.StringFrom("https://example.test/changed")
	if err = db.UpsertVideos(context.Background(), &v); err != nil {
		t.Fatal(err)
	}
	changed, err := loadPodcastInput(context.Background(), db, "episode")
	if err != nil {
		t.Fatal(err)
	}
	if changed.transcriptKey == input.transcriptKey {
		t.Fatal("enclosure metadata did not invalidate transcript")
	}
	source := database.PodcastTranscript{VideoID: "episode", URL: "https://example.test/publisher", MIMEType: "text/vtt"}
	if err = db.UpsertPodcastTranscript(context.Background(), source); err != nil {
		t.Fatal(err)
	}
	publisher, err := loadPodcastInput(context.Background(), db, "episode")
	if err != nil {
		t.Fatal(err)
	}
	if publisher.transcriptKey == changed.transcriptKey {
		t.Fatal("publisher metadata did not invalidate transcript")
	}
	if err = db.DeletePodcastTranscript(context.Background(), "episode"); err != nil {
		t.Fatal(err)
	}
	removed, err := loadPodcastInput(context.Background(), db, "episode")
	if err != nil {
		t.Fatal(err)
	}
	if removed.transcriptKey != changed.transcriptKey {
		t.Fatal("removed publisher remained an input")
	}
}

func TestPodcastProgressiveRecoveryAndRetryReuseCompleteTranscript(t *testing.T) {
	library, path := podcastLogicFixtureDatabase(t)
	db := library.DB
	model := library.Podcasts.model
	ctx := context.Background()
	input, err := loadPodcastInput(ctx, db, "episode")
	if err != nil {
		t.Fatal(err)
	}
	var generated, scans atomic.Int32
	preparer := podcastProcessor{Library: library, generate: func(context.Context, database.Client, podcastInput) (database.PodcastTranscriptContent, error) {
		generated.Add(1)
		return fakeGeneratedContent(), nil
	}}
	job, err := db.EnqueuePodcastProcessingJob(ctx, "episode", input.jobKey, model, podcastSegmentsPromptVersion)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate crash after transcript persistence but before analysis completion.
	old, claimed, err := db.ClaimPodcastProcessingJob(ctx, "old", 10*time.Millisecond)
	if err != nil || !claimed {
		t.Fatalf("claim: %v", err)
	}
	if _, _, err = preparer.prepare(ctx, input); err != nil {
		t.Fatal(err)
	}
	recoveredDB, err := database.NewPostgresClient(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { recoveredDB.Close() })
	replica := &Library{DB: recoveredDB, Podcasts: NewPodcasts(nil, nil, nil)}
	replica.Podcasts.transcriptionEnabled = true
	joined, err := recoveredDB.EnqueuePodcastProcessingJob(ctx, "episode", input.jobKey, model, podcastSegmentsPromptVersion)
	if err != nil || joined.ID != job.ID || joined.Token != old.Token || joined.Status != database.PodcastSegmentRunning {
		t.Fatalf("shared job join changed active ownership: %+v %v", joined, err)
	}
	p := podcastProcessor{Library: replica, generateChunks: func(context.Context, database.Client, podcastInput, func(podcastTranscriptChunk) error) (database.PodcastTranscriptContent, error) {
		t.Error("recovery or retry regenerated a persisted complete transcript")
		return database.PodcastTranscriptContent{}, errors.New("unexpected transcription")
	}, scanChunk: func(ctx context.Context, scan podcastScanInput, _, _ string, publish func(podcastScanPiece) error) ([]podcastScanPiece, error) {
		attempt := scans.Add(1)
		if scan.CoreIndex != 0 || scan.FirstChunk != 0 || scan.LastChunk != 1 || scan.TotalChunks != 6 || scan.DurationMS != 3600000 || len(scan.Cues) != 1 {
			t.Errorf("cached transcript was not split into scan cores with neighbor context: %+v", scan)
			return nil, errors.New("invalid scan context")
		}
		status, err := replica.GetPodcastSegmentStatus(ctx, "episode")
		if err != nil || status.Phase != "scanning" || status.Source != "generated" || status.DurationMS != 3600000 {
			t.Errorf("scanning status: %+v, %v", status, err)
			return nil, errors.New("invalid scanning status")
		}
		if attempt == 1 {
			return nil, errors.New("transient scan error")
		}
		cue := scan.Cues[0]
		piece := podcastScanPiece{FirstChunk: scan.CoreIndex, LastChunk: scan.CoreIndex, Segments: []database.PodcastSegment{{Category: "sponsor", Reason: "Paid sponsor message", StartMS: cue.StartMS, EndMS: cue.EndMS, StartCue: 0, EndCue: 0, StartText: cue.Text, EndText: cue.Text}}}
		if err := publish(piece); err != nil {
			return nil, err
		}
		return []podcastScanPiece{piece}, nil
	}}
	time.Sleep(15 * time.Millisecond)
	recovered, claimed, err := recoveredDB.ClaimPodcastProcessingJob(ctx, "recovered", podcastJobLease)
	if err != nil || !claimed || recovered.ID != old.ID || recovered.Token == old.Token {
		t.Fatalf("recover shared expired job: %+v %v", recovered, err)
	}
	if ok, err := db.FinishPodcastProcessingJob(ctx, old.ID, old.Token, database.PodcastSegmentReady, ""); err != nil || ok {
		t.Fatalf("expired worker could finish the reclaimed job: %v %v", ok, err)
	}
	p.run(recovered)
	for i := 0; i < 3; i++ {
		status, err := library.GetPodcastSegmentStatus(ctx, "episode")
		if err != nil || status.Status != "failed" || status.Error != "model_output_invalid" || scans.Load() != 1 || generated.Load() != 1 {
			t.Fatalf("GET retried failed processing or lost its error: %+v scans=%d generated=%d err=%v", status, scans.Load(), generated.Load(), err)
		}
	}
	retry, err := db.EnqueuePodcastProcessingJob(ctx, "episode", input.jobKey, model, podcastSegmentsPromptVersion)
	if err != nil || retry.ID != job.ID || retry.Status != database.PodcastSegmentPending || retry.Token != "" {
		t.Fatalf("retry: %v", err)
	}
	claimedJob, claimed, err := recoveredDB.ClaimPodcastProcessingJob(ctx, "retry", podcastJobLease)
	if err != nil || !claimed {
		t.Fatalf("retry claim: %v", err)
	}
	p.run(claimedJob)
	status, err := library.GetPodcastSegmentStatus(ctx, "episode")
	if err != nil || status.Status != "ready" || len(status.Segments) != 1 || generated.Load() != 1 || scans.Load() != 2 {
		t.Fatalf("ready: %+v, gen=%d scans=%d err=%v", status, generated.Load(), scans.Load(), err)
	}
	readyJob, err := db.GetPodcastProcessingJob(ctx, "episode", input.jobKey, model, podcastSegmentsPromptVersion)
	if err != nil || readyJob.AnalysisID == "" || readyJob.ID != job.ID {
		t.Fatalf("completed retry lost its shared analysis identity: %+v %v", readyJob, err)
	}
	inputs, err := db.GetPodcastSegmentAnalysisInputs(ctx, readyJob.AnalysisID)
	var provenance map[string]any
	if err != nil || json.Unmarshal(inputs, &provenance) != nil || provenance["transcript_source_key"] != input.transcriptKey || provenance["source_fingerprint"] != input.validation.Fingerprint || provenance["model"] != model || provenance["prompt_version"] != podcastSegmentsPromptVersion {
		t.Fatalf("ready segments lost their generation inputs: %s, %v", inputs, err)
	}
	cached, err := library.EnsurePodcastSegmentAnalysis(ctx, "episode")
	if err != nil || cached.Status != "ready" || len(cached.Segments) != 1 {
		t.Fatalf("provider disabled lost completed cached scan: %+v %v", cached, err)
	}
	joined, err = db.EnqueuePodcastProcessingJob(ctx, "episode", input.jobKey, model, podcastSegmentsPromptVersion)
	if err != nil || joined.Status != "ready" || joined.ID != job.ID {
		t.Fatalf("ready join: %+v %v", joined, err)
	}
	if _, claim, err := db.ClaimPodcastProcessingJob(ctx, "unneeded", podcastJobLease); err != nil || claim {
		t.Fatalf("completed scan claimed again: %v", err)
	}
}

func TestPodcastJobPreparationAndSilentTranscript(t *testing.T) {
	library := podcastLogicFixture(t)
	db := library.DB
	ctx := context.Background()
	input, err := loadPodcastInput(ctx, db, "episode")
	if err != nil {
		t.Fatal(err)
	}
	p := podcastProcessor{Library: library, generate: func(ctx context.Context, _ database.Client, _ podcastInput) (database.PodcastTranscriptContent, error) {
		status, err := library.GetPodcastSegmentStatus(ctx, "episode")
		if err != nil || status.Phase != "preparing" {
			t.Fatalf("preparation phase: %+v %v", status, err)
		}
		content := fakeGeneratedContent()
		content.CuesJSON = []byte("[]")
		return content, nil
	}, scanChunk: func(context.Context, podcastScanInput, string, string, func(podcastScanPiece) error) ([]podcastScanPiece, error) {
		t.Fatal("silence should not scan")
		return nil, nil
	}}
	if _, err = db.EnqueuePodcastProcessingJob(ctx, "episode", input.jobKey, library.Podcasts.model, podcastSegmentsPromptVersion); err != nil {
		t.Fatal(err)
	}
	job, claim, err := db.ClaimPodcastProcessingJob(ctx, "silence", podcastJobLease)
	if err != nil || !claim {
		t.Fatal(err)
	}
	p.run(job)
	status, err := library.GetPodcastSegmentStatus(ctx, "episode")
	if err != nil || status.Status != "ready" || len(status.Segments) != 0 {
		t.Fatalf("silence: %+v %v", status, err)
	}
}

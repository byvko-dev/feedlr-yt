package logic

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aarondl/null/v9"
	"github.com/cufee/feedlr-yt/internal/api/openrouter"
	"github.com/cufee/feedlr-yt/internal/database"
	"github.com/cufee/feedlr-yt/internal/database/dbtest"
	"github.com/cufee/feedlr-yt/internal/database/models"
	"github.com/cufee/feedlr-yt/tests/mock"
	"github.com/matryer/is"
)

func podcastLogicFixture(t *testing.T) *Library {
	t.Helper()
	l, _ := podcastLogicFixtureDatabase(t)
	return l
}

func podcastLogicFixtureDatabase(t *testing.T) (*Library, string) {
	t.Helper()
	check, ctx := is.New(t), t.Context()
	path := dbtest.URL(t)
	db, err := database.NewPostgresClient(path)
	check.NoErr(err)
	t.Cleanup(func() { db.Close() })
	check.NoErr(db.UpsertChannel(ctx, &models.Channel{ID: "podcast"}))
	check.NoErr(db.UpsertVideos(ctx, &models.Video{ID: "episode", ChannelID: "podcast", Type: "podcast_episode", MediaURL: null.StringFrom("https://example.test/audio"), Duration: 3600}))
	l := &Library{DB: db, Podcasts: NewPodcasts(nil, nil, nil)}
	l.Podcasts.transcriptionEnabled = true
	t.Cleanup(l.Podcasts.Close)
	// Cached playback POSTs must not contact the audio host.
	check.NoErr(db.SavePodcastSourceValidation(ctx, database.PodcastSourceValidation{VideoID: "episode", MetadataKey: podcastEpisode(t, l).metadataKey, Fingerprint: "fixture", ValidatedAt: time.Now()}))
	return l, path
}

func podcastEpisode(t *testing.T, l *Library) podcastInput {
	t.Helper()
	input, err := loadPodcastInput(t.Context(), l.DB, "episode")
	if err != nil {
		t.Fatal(err)
	}
	return input
}

func podcastStatus(t *testing.T, l *Library, want string) PodcastSegmentStatus {
	t.Helper()
	s, err := l.GetPodcastSegmentStatus(t.Context(), "episode")
	if err != nil || s.Status != want {
		t.Fatalf("want %s, got %+v: %v", want, s, err)
	}
	return s
}

func TestPodcastProvidersAreScopedToLibrary(t *testing.T) {
	t.Setenv("PODCAST_SEGMENTS_MODEL", "cached/model")
	check, ctx := is.New(t), t.Context()
	offline := podcastLogicFixture(t)
	online := &Library{DB: offline.DB, Podcasts: NewPodcasts(nil, openrouter.New("test-key", "other/model"), nil)}
	defer online.Podcasts.Close()
	_, err := offline.DB.EnqueuePodcastProcessingJob(ctx, "episode", podcastEpisode(t, offline).jobKey, "other/model", podcastSegmentsPromptVersion)
	check.NoErr(err)
	podcastStatus(t, online, "pending")
	podcastStatus(t, offline, "idle")
	s, err := offline.EnsurePodcastSegmentAnalysis(ctx, "episode")
	check.NoErr(err)
	check.Equal(s, PodcastSegmentStatus{Status: "unavailable", Error: "provider_disabled"})
	_, err = offline.SearchPodcasts(ctx, "test", 1)
	check.True(errors.Is(err, ErrPodcastSearchUnavailable))
}

func TestPodcastCloseCancelsAndJoinsWorkersAndValidation(t *testing.T) {
	check, ctx := is.New(t), t.Context()
	l := podcastLogicFixture(t)
	started := make(chan string, 3)
	var finished atomic.Int32
	l.Podcasts.media.Transport = mock.Transport(func(r *http.Request) (*http.Response, error) {
		started <- r.Method + " " + r.URL.Path
		<-r.Context().Done()
		finished.Add(1)
		return nil, r.Context().Err()
	})
	l.Podcasts.ai = openrouter.New("test", l.Podcasts.model)
	input := podcastEpisode(t, l)
	other := *input.video
	other.ID, other.MediaURL = "second", null.StringFrom("https://example.test/second")
	check.NoErr(l.DB.UpsertVideos(ctx, &other))
	second, err := loadPodcastInput(ctx, l.DB, other.ID)
	check.NoErr(err)
	_, err = l.DB.EnqueuePodcastProcessingJob(ctx, other.ID, second.jobKey, l.Podcasts.model, podcastSegmentsPromptVersion)
	check.NoErr(err)
	listener, leave := context.WithCancel(ctx)
	_, err = l.EnsurePodcastSegmentAnalysis(listener, "episode")
	leave()
	check.NoErr(err)
	l.StartPodcastProcessingWorkers()
	validation := make(chan error, 1)
	go func() {
		_, err := l.revalidatePodcastInput(ctx, input, true)
		validation <- err
	}()
	want := map[string]bool{"GET /audio": true, "GET /second": true, "HEAD /audio": true}
	for len(want) > 0 {
		select {
		case request := <-started:
			if !want[request] {
				t.Fatalf("duplicate or unexpected worker request %q", request)
			}
			delete(want, request)
		case <-time.After(5 * time.Second):
			t.Fatalf("missing requests: %v", want)
		}
	}
	l.Podcasts.Close()
	check.Equal(finished.Load(), int32(3))
	check.True(errors.Is(<-validation, context.Canceled))
	for _, id := range []string{"episode", "second"} {
		s, err := l.GetPodcastSegmentStatus(ctx, id)
		check.NoErr(err)
		check.Equal(s, PodcastSegmentStatus{Status: "running", Phase: "preparing"}) // Recoverable after lease expiry.
	}
}

func TestPodcastPublisherFallbackAndCaching(t *testing.T) {
	l := podcastLogicFixture(t)
	_, generated := progressiveFixtureChunks(t, 1)
	for _, tc := range []struct {
		name, mime, body               string
		status, downloads, generations int
	}{
		{"vtt", "text/vtt; charset=utf-8", "WEBVTT\n\n00:01.250 --> 00:03.500 align:start\nHello <i>world</i>", 200, 1, 0},
		{"srt", "application/x-subrip", "1\r\n00:00:01,250 --> 00:00:03,500\r\nHello\r\nworld", 200, 1, 0},
		{"untimed", "text/plain", "Hello", 200, 0, 1},
		{"failure", "text/vtt", "", 503, 1, 1},
		{"truncated", "text/vtt", "00:00:01.000 -->\nWelcome", 200, 1, 1},
		{"unordered", "text/vtt", "00:03.000 --> 00:04.000\nA\n\n00:01.000 --> 00:02.000\nB", 200, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			check, ctx := is.New(t), t.Context()
			url := "https://example.test/" + tc.name
			check.NoErr(l.DB.UpsertPodcastTranscript(ctx, database.PodcastTranscript{VideoID: "episode", URL: url, MIMEType: tc.mime}))
			input := podcastEpisode(t, l)
			var downloads, generations int
			l.Podcasts.media.Transport = mock.Transport(func(r *http.Request) (*http.Response, error) {
				downloads++
				check.Equal(r.URL.String(), url)
				return mock.Response(tc.status, tc.body), nil
			})
			p := podcastProcessor{Library: l, generate: func(context.Context, database.Client, podcastInput) (database.PodcastTranscriptContent, error) {
				generations++
				return generated, nil
			}}
			for range 2 {
				content, cues, err := p.prepare(ctx, input)
				check.NoErr(err)
				check.Equal(content.ContentHash, podcastSHA256(content.CuesJSON))
				if tc.generations == 0 {
					check.Equal(content.Source, "publisher")
					check.Equal(cues, []transcriptCue{{StartMS: 1250, EndMS: 3500, Text: "Hello world"}})
				} else {
					check.Equal(content.Source, "generated")
					check.Equal(content.CuesJSON, generated.CuesJSON)
				}
				s := podcastStatus(t, l, "idle")
				check.True(s.TranscriptReady && s.Source == content.Source && s.DurationMS == content.DurationMS)
				check.Equal(downloads, tc.downloads)
				check.Equal(generations, tc.generations)
			}
		})
	}
}

func TestPodcastTranscriptionFlagAndInputInvalidation(t *testing.T) {
	check, ctx := is.New(t), t.Context()
	l := podcastLogicFixture(t)
	first := podcastEpisode(t, l)
	t.Setenv("PODCAST_TRANSCRIPTION_ENABLED", "false")
	l.Podcasts = NewPodcasts(nil, nil, nil)
	defer l.Podcasts.Close()
	p := podcastProcessor{Library: l}
	_, _, err := p.prepare(ctx, first)
	var failure *podcastProcessingError
	check.True(errors.As(err, &failure) && failure.code == "transcription_disabled")
	v := first.video
	v.Description = "Updated notes"
	check.NoErr(l.DB.UpsertVideos(ctx, v))
	notes := podcastEpisode(t, l)
	check.Equal(notes.transcriptKey, first.transcriptKey)
	check.True(notes.jobKey != first.jobKey)
	v.MediaURL = null.StringFrom("https://example.test/changed")
	check.NoErr(l.DB.UpsertVideos(ctx, v))
	audio := podcastEpisode(t, l)
	check.True(audio.transcriptKey != notes.transcriptKey)
	check.NoErr(l.DB.UpsertPodcastTranscript(ctx, database.PodcastTranscript{VideoID: "episode", URL: "https://example.test/publisher", MIMEType: "text/vtt"}))
	check.True(podcastEpisode(t, l).transcriptKey != audio.transcriptKey)
	check.NoErr(l.DB.DeletePodcastTranscript(ctx, "episode"))
	check.Equal(podcastEpisode(t, l).transcriptKey, audio.transcriptKey)
}

func TestPodcastProgressiveRecoveryAndRetryReuseCompleteTranscript(t *testing.T) {
	check, ctx := is.New(t), t.Context()
	l, path := podcastLogicFixtureDatabase(t)
	v := podcastEpisode(t, l).video
	v.Description = "<p>Sponsored by Acme &amp; Co.</p>"
	check.NoErr(l.DB.UpsertVideos(ctx, v))
	input := podcastEpisode(t, l)
	old := progressiveClaim(t, l)
	chunks, content := progressiveFixtureChunks(t, 1)
	content.DurationMS = 1200000 // Second core has only neighboring speech.
	p := podcastProcessor{Library: l, generate: func(context.Context, database.Client, podcastInput) (database.PodcastTranscriptContent, error) {
		return content, nil
	}}
	saved, _, err := p.prepare(ctx, input)
	check.NoErr(err)
	// The first worker crashed after saving the transcript. Expire its lease explicitly.
	conn, err := sql.Open("pgx", path)
	check.NoErr(err)
	defer conn.Close()
	_, err = conn.ExecContext(ctx, "UPDATE podcast_processing_jobs SET lease_until_ms = 0 WHERE id = $1", old.ID)
	check.NoErr(err)
	db, err := database.NewPostgresClient(path)
	check.NoErr(err)
	defer db.Close()
	var efforts []string
	transport := mock.Transport(func(r *http.Request) (*http.Response, error) {
		var req struct {
			Messages  []struct{ Content string }
			Reasoning struct{ Effort string }
		}
		if r.URL.Path != "/api/v1/chat/completions" || json.NewDecoder(r.Body).Decode(&req) != nil || len(req.Messages) != 2 {
			return nil, fmt.Errorf("unexpected provider request: %s", r.URL)
		}
		efforts = append(efforts, req.Reasoning.Effort)
		prompt, body := req.Messages[0].Content, req.Messages[1].Content
		answer := `{"windows":[]}`
		switch {
		case prompt == sponsorExtractionPrompt:
			if body != "Sponsored by Acme & Co." {
				t.Errorf("notes: %s", body)
			}
			answer = `{"sponsors":[" Acme ","acme","", "` + strings.Repeat("x", 161) + `"]}`
		case strings.HasPrefix(prompt, segmentDiscoveryPrompt):
			if !strings.Contains(body, `"show_notes_explicit_sponsors":["Acme"]`) {
				t.Errorf("missing normalized notes: %s", body)
			}
		case strings.HasPrefix(prompt, segmentConfirmationPrompt):
			if strings.Contains(body, "show_notes_explicit_sponsors") {
				t.Errorf("biased confirmation: %s", body)
			}
		default:
			return nil, errors.New("unexpected model pass")
		}
		if len(efforts) > 5 {
			answer = segmentTestResponse(0, segmentTestAnswer(chunks[0].Cues, 0, 0, "sponsor")).Content
		}
		return mock.Response(200, fmt.Sprintf(`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":%q}}],"usage":{"cost":0.002}}`, answer)), nil
	})
	ai := openrouter.NewWithHTTPClient("test", old.Model, &http.Client{Transport: transport})
	replica := &Library{DB: db, Podcasts: NewPodcastsWithTransport(nil, ai, nil, transport)}
	defer replica.Podcasts.Close()
	p = podcastProcessor{Library: replica, scanChunk: replica.Podcasts.inferPodcastChunkSegments}
	recovered, ok, err := db.ClaimPodcastProcessingJob(ctx, "replacement", podcastJobLease)
	check.NoErr(err)
	check.True(ok && recovered.ID == old.ID && recovered.Token != old.Token)
	p.run(recovered)
	s := podcastStatus(t, l, "failed")
	check.True(s.Error == "model_output_invalid" && s.TranscriptReady && len(s.Segments) == 0)
	check.Equal(efforts, []string{"low", "medium", "medium", "high", "high"})
	retry := progressiveClaim(t, replica)
	check.Equal(retry.ID, old.ID)
	p.run(retry)
	s = podcastStatus(t, l, "ready")
	check.Equal(efforts, []string{"low", "medium", "medium", "high", "high", "medium", "high"})
	check.True(s.TranscriptReady && s.Source == "generated" && s.DurationMS == 1200000)
	check.Equal(len(s.Segments), 1)
	segment := s.Segments[0]
	check.True(segment.Brand == "Acme" && segment.StartMS == 2000 && segment.EndMS == 4000 && segment.StartText == chunks[0].Cues[0].Text)
	inputs := progressiveInvalidationInputs(t, l)
	for key, want := range map[string]string{"transcript_source_key": input.transcriptKey, "source_fingerprint": input.validation.Fingerprint, "model": old.Model, "prompt_version": old.PromptVersion, "transcript_content_sha256": saved.ContentHash} {
		check.Equal(string(inputs[key]), fmt.Sprintf("%q", want))
	}
	cached, err := l.EnsurePodcastSegmentAnalysis(ctx, "episode")
	check.NoErr(err)
	check.Equal(cached, s)
	_, claimed, err := db.ClaimPodcastProcessingJob(ctx, "unneeded", podcastJobLease)
	check.NoErr(err)
	check.True(!claimed)
}

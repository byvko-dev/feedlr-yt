package database

import (
	"fmt"
	"testing"
	"time"

	"github.com/aarondl/null/v9"
	"github.com/cufee/feedlr-yt/internal/database/models"
	"github.com/matryer/is"
)

func podcastProcessingFixture(t *testing.T, count int) []*postgresClient {
	t.Helper()
	is, ctx := is.New(t), t.Context()
	clients := newTestClients(t, 2)
	is.NoErr(clients[0].UpsertChannel(ctx, &models.Channel{ID: "podcast"}))
	for i := range count {
		is.NoErr(clients[0].UpsertVideos(ctx, &models.Video{
			ID: fmt.Sprintf("episode-%d", i), ChannelID: "podcast", Type: "podcast_episode",
			MediaURL: null.StringFrom("https://example.com/audio.mp3"),
		}))
	}
	return clients
}

func TestPodcastTranscriptContentCacheSeparatesMetadataVersions(t *testing.T) {
	is, ctx := is.New(t), t.Context()
	clients := podcastProcessingFixture(t, 1)
	c, peer := clients[0], clients[1]
	v := PodcastTranscriptContent{
		VideoID: "episode-0", SourceKey: "source-v1", Source: "transcription", SourceURL: "https://example.com/audio.mp3",
		ContentHash: "content-v1", Model: "whisper", DurationMS: 90000,
		CuesJSON: []byte(`[{"text":"Complete episode"}]`), UsageJSON: []byte(`{"seconds":90}`), InputJSON: []byte(`{"metadata_key":"v1"}`),
	}
	is.NoErr(c.SavePodcastTranscriptContent(ctx, v))
	publisher := PodcastTranscript{VideoID: v.VideoID, URL: "https://example.com/publisher.vtt", MIMEType: "text/vtt", Language: "en", Rel: "captions"}
	is.NoErr(peer.UpsertPodcastTranscript(ctx, publisher))
	got, err := c.GetPodcastTranscript(ctx, v.VideoID)
	is.NoErr(err)
	is.Equal(got, publisher)
	is.NoErr(c.DeletePodcastTranscript(ctx, v.VideoID))
	_, err = peer.GetPodcastTranscript(ctx, v.VideoID)
	is.True(IsErrNotFound(err))
	_, err = peer.GetPodcastTranscriptContent(ctx, v.VideoID, "source-v2")
	is.True(IsErrNotFound(err))
	other := v
	other.SourceKey, other.ContentHash = "source-v2", "content-v2"
	is.NoErr(peer.SavePodcastTranscriptContent(ctx, other))
	stored, err := c.GetPodcastTranscriptContent(ctx, v.VideoID, v.SourceKey)
	is.NoErr(err)
	is.Equal(stored, v)
	_, err = c.conn.Exec(ctx, "DELETE FROM videos WHERE id = ?", v.VideoID)
	is.NoErr(err)
	_, err = peer.GetPodcastTranscriptContent(ctx, v.VideoID, v.SourceKey)
	is.True(IsErrNotFound(err))
}

func TestPodcastSourceValidationPersistsNewestInputsByMetadataVersion(t *testing.T) {
	is, ctx := is.New(t), t.Context()
	clients := podcastProcessingFixture(t, 1)
	c, peer := clients[0], clients[1]
	initial := PodcastSourceValidation{
		VideoID: "episode-0", MetadataKey: "metadata-v1", Fingerprint: "audio-v1", InputJSON: []byte(`{"etag":"v1"}`),
		ValidatedAt: time.Date(2026, 10, 10, 10, 10, 10, 123456000, time.FixedZone("offset", -3*60*60)),
	}
	newest := initial
	newest.Fingerprint, newest.InputJSON = "audio-v2", []byte(`{"etag":"v2"}`)
	newest.ValidatedAt = initial.ValidatedAt.Add(time.Minute)
	is.NoErr(c.SavePodcastSourceValidation(ctx, initial))
	is.NoErr(peer.SavePodcastSourceValidation(ctx, newest))
	is.NoErr(c.SavePodcastSourceValidation(ctx, initial)) // late response
	_, err := peer.GetPodcastSourceValidation(ctx, initial.VideoID, "metadata-v2")
	is.True(IsErrNotFound(err))
	other := newest
	other.MetadataKey, other.Fingerprint, other.InputJSON = "metadata-v2", "other-audio", nil
	is.NoErr(peer.SavePodcastSourceValidation(ctx, other))
	stored, err := c.GetPodcastSourceValidation(ctx, other.VideoID, other.MetadataKey)
	is.NoErr(err)
	is.Equal(stored.Fingerprint, "other-audio")
	is.Equal(string(stored.InputJSON), "{}")
	stored, err = c.GetPodcastSourceValidation(ctx, initial.VideoID, initial.MetadataKey)
	is.NoErr(err)
	is.Equal(stored.Fingerprint, newest.Fingerprint)
	is.Equal(stored.InputJSON, newest.InputJSON)
	is.True(stored.ValidatedAt.Equal(newest.ValidatedAt))
	_, err = c.conn.Exec(ctx, "DELETE FROM videos WHERE id = ?", initial.VideoID)
	is.NoErr(err)
	_, err = peer.GetPodcastSourceValidation(ctx, initial.VideoID, initial.MetadataKey)
	is.True(IsErrNotFound(err))
}

func TestPodcastProcessingConcurrentEnqueueSharesJobAndInvalidatesInputs(t *testing.T) {
	is, ctx := is.New(t), t.Context()
	clients := podcastProcessingFixture(t, 1)
	jobs := concurrently(t, 2, func(i int) (PodcastProcessingJob, error) {
		return clients[i].EnqueuePodcastProcessingJob(ctx, "episode-0", "source", "model", "prompt")
	})
	is.Equal(jobs[0].Status, PodcastSegmentPending)
	is.Equal(jobs[0].ID, jobs[1].ID)
	for _, input := range [][3]string{{"new-source", "model", "prompt"}, {"source", "new-model", "prompt"}, {"source", "model", "new-prompt"}} {
		job, err := clients[1].EnqueuePodcastProcessingJob(ctx, "episode-0", input[0], input[1], input[2])
		is.NoErr(err)
		is.True(job.ID != jobs[0].ID)
	}
}

func TestPodcastProcessingClaimLimitsAcrossConnections(t *testing.T) {
	is, ctx := is.New(t), t.Context()
	clients := podcastProcessingFixture(t, 4)
	for i := range 4 {
		_, err := clients[0].EnqueuePodcastProcessingJob(ctx, fmt.Sprintf("episode-%d", i), "source", "model", "prompt")
		is.NoErr(err)
	}
	jobs := concurrently(t, 4, func(i int) (PodcastProcessingJob, error) {
		job, claimed, err := clients[i%2].ClaimPodcastProcessingJob(ctx, fmt.Sprintf("worker-%d", i), time.Minute)
		if err == nil && claimed != (job.ID != "") {
			return job, fmt.Errorf("claimed=%v, job=%+v", claimed, job)
		}
		return job, err
	})
	claimed := map[string]bool{}
	var active PodcastProcessingJob
	for i, job := range jobs {
		if job.ID == "" {
			continue
		}
		is.True(!claimed[job.ID])
		is.Equal(job.Status, PodcastSegmentRunning)
		is.Equal(job.Token, fmt.Sprintf("worker-%d", i))
		claimed[job.ID] = true
		active = job
	}
	is.Equal(len(claimed), 2)
	wantResult(t, true)(clients[1].FinishPodcastProcessingJob(ctx, active.ID, active.Token, PodcastSegmentReady, ""))
	next := claimPodcastJob(t, clients[0], "next-worker")
	is.True(!claimed[next.ID])
}

func claimPodcastJob(t *testing.T, c *postgresClient, owner string) PodcastProcessingJob {
	t.Helper()
	job, claimed, err := c.ClaimPodcastProcessingJob(t.Context(), owner, time.Minute)
	if err != nil || !claimed || job.Token != owner {
		t.Fatalf("claim for %s: %+v, claimed=%v, err=%v", owner, job, claimed, err)
	}
	return job
}

func TestPodcastProcessingExpiredLeaseRecoversAndFencesOldOwner(t *testing.T) {
	is, ctx := is.New(t), t.Context()
	accept, reject := wantResult(t, true), wantResult(t, false)
	clients := podcastProcessingFixture(t, 1)
	c, peer := clients[0], clients[1]
	queued, err := c.EnqueuePodcastProcessingJob(ctx, "episode-0", "source", "model", "prompt")
	is.NoErr(err)
	job := claimPodcastJob(t, c, "old-owner")
	is.Equal(job.ID, queued.ID)
	accept(c.UpdatePodcastProcessingJob(ctx, job.ID, job.Token, "analyzing", "transcript", "analysis", 12345))
	_, err = peer.conn.Exec(ctx, "UPDATE podcast_processing_jobs SET lease_until_ms = 0 WHERE id = ?", job.ID)
	is.NoErr(err)
	reject(c.RenewPodcastProcessingJob(ctx, job.ID, job.Token, time.Minute))
	reject(c.FinishPodcastProcessingJob(ctx, job.ID, job.Token, PodcastSegmentReady, ""))
	recovered := claimPodcastJob(t, peer, "new-owner")
	is.Equal(recovered.ID, job.ID)
	is.Equal(recovered.TranscriptHash, "transcript")
	is.Equal(recovered.DurationMS, 12345)
	reject(c.UpdatePodcastProcessingJob(ctx, job.ID, job.Token, "stale", "wrong", "wrong", 1))
	reject(c.FinishPodcastProcessingJob(ctx, job.ID, job.Token, PodcastSegmentFailed, "stale"))
	accept(peer.RenewPodcastProcessingJob(ctx, job.ID, recovered.Token, time.Minute))
	accept(peer.FinishPodcastProcessingJob(ctx, job.ID, recovered.Token, PodcastSegmentReady, ""))
	finished, err := c.GetPodcastProcessingJob(ctx, job.VideoID, job.SourceKey, job.Model, job.PromptVersion)
	is.NoErr(err)
	is.True(finished.Status == PodcastSegmentReady && finished.TranscriptHash == "transcript" && finished.Token == "")
}

func TestPodcastProcessingExplicitRetryPreservesTranscriptCache(t *testing.T) {
	is, ctx := is.New(t), t.Context()
	clients := podcastProcessingFixture(t, 1)
	c, peer := clients[0], clients[1]
	accept := wantResult(t, true)
	// Silent chunks are complete cache entries too, even when a later chunk fails.
	chunks := []PodcastTranscriptContent{
		{VideoID: "episode-0", SourceKey: "source", ContentHash: "hash", CuesJSON: []byte(`[{"text":"Cached"}]`), InputJSON: []byte(`{}`)},
		{VideoID: "episode-0", SourceKey: "source/chunk/1", ContentHash: "silent", CuesJSON: []byte(`[]`), InputJSON: []byte(`{"chunk_index":1}`)},
	}
	for _, chunk := range chunks {
		is.NoErr(c.SavePodcastTranscriptContent(ctx, chunk))
	}
	initial, err := c.EnqueuePodcastProcessingJob(ctx, "episode-0", "source", "model", "prompt")
	is.NoErr(err)
	for i, terminal := range []string{PodcastSegmentFailed, PodcastSegmentUnavailable, PodcastSegmentReady} {
		job := claimPodcastJob(t, c, fmt.Sprintf("owner-%d", i))
		accept(c.UpdatePodcastProcessingJob(ctx, job.ID, job.Token, "analyzing", "hash", "analysis", 10000))
		active, err := peer.EnqueuePodcastProcessingJob(ctx, job.VideoID, job.SourceKey, job.Model, job.PromptVersion)
		is.NoErr(err)
		is.True(active.Token == job.Token && active.Status == PodcastSegmentRunning)
		accept(c.FinishPodcastProcessingJob(ctx, job.ID, job.Token, terminal, "failure"))
		_, claimed, err := peer.ClaimPodcastProcessingJob(ctx, "automatic-retry", time.Minute)
		is.NoErr(err)
		is.True(!claimed)
		retry, err := peer.EnqueuePodcastProcessingJob(ctx, job.VideoID, job.SourceKey, job.Model, job.PromptVersion)
		is.NoErr(err)
		is.True(retry.ID == initial.ID && retry.TranscriptHash == "hash" && retry.DurationMS == 10000)
		if terminal == PodcastSegmentReady {
			is.Equal(retry.Status, PodcastSegmentReady)
		} else {
			is.Equal(retry.Status, PodcastSegmentPending)
			is.True(retry.Error == "" && retry.Token == "" && retry.AnalysisID == "")
		}
		for _, chunk := range chunks {
			cached, err := peer.GetPodcastTranscriptContent(ctx, chunk.VideoID, chunk.SourceKey)
			is.NoErr(err)
			is.Equal(cached.CuesJSON, chunk.CuesJSON)
			is.Equal(cached.ContentHash, chunk.ContentHash)
			is.Equal(cached.InputJSON, chunk.InputJSON)
		}
	}
}

func TestPodcastTranscriptionSlotsEnforceGlobalLimitAndRecover(t *testing.T) {
	is, ctx := is.New(t), t.Context()
	clients := newTestClients(t, 2)
	tokens := []string{"a", "b", "c", "d", "e", "f"}
	wins := concurrently(t, len(tokens), func(i int) (bool, error) {
		return clients[i%2].AcquirePodcastTranscriptionSlot(ctx, tokens[i], time.Minute)
	})
	var active []string
	for i, won := range wins {
		if won {
			active = append(active, tokens[i])
		}
	}
	is.Equal(len(active), 4)
	accept, reject := wantResult(t, true), wantResult(t, false)
	accept(clients[1].AcquirePodcastTranscriptionSlot(ctx, active[0], time.Minute))
	is.NoErr(clients[1].ReleasePodcastTranscriptionSlot(ctx, active[0]))
	accept(clients[0].AcquirePodcastTranscriptionSlot(ctx, "replacement", time.Minute))
	_, err := clients[0].conn.Exec(ctx, "UPDATE podcast_transcription_slots SET lease_until_ms = 0 WHERE token = ?", active[1])
	is.NoErr(err)
	accept(clients[1].AcquirePodcastTranscriptionSlot(ctx, "recovered", time.Minute))
	reject(clients[0].AcquirePodcastTranscriptionSlot(ctx, active[1], time.Minute))
}

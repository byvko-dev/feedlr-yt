package database

import (
	"slices"
	"testing"
	"time"

	"github.com/matryer/is"
)

func linkedPodcastAggregate(t *testing.T, c *postgresClient) (PodcastProcessingJob, PodcastSegmentAnalysis) {
	t.Helper()
	is, ctx := is.New(t), t.Context()
	_, err := c.EnqueuePodcastProcessingJob(ctx, "episode-0", "source", "model", "prompt")
	is.NoErr(err)
	job := claimPodcastJob(t, c, "original-owner")
	analysis, acquired, err := c.AcquirePodcastSegmentAnalysis(ctx, job.VideoID, "aggregate-hash", "url", job.Model, job.PromptVersion)
	is.NoErr(err)
	is.True(acquired)
	wantResult(t, true)(c.UpdatePodcastProcessingJob(ctx, job.ID, job.Token, "scanning", analysis.TranscriptHash, analysis.ID, 1200000))
	return job, analysis
}

func checkAnalysis(t *testing.T, c *postgresClient, a PodcastSegmentAnalysis, status string, segments []PodcastSegment, inputs string) {
	t.Helper()
	stored, err := c.GetPodcastSegmentAnalysis(t.Context(), a.VideoID, a.TranscriptHash, a.Model, a.PromptVersion)
	if err != nil || stored.Status != status || stored.CompletedAt.Valid != (status == PodcastSegmentReady) || !slices.Equal(stored.Segments, segments) {
		t.Fatalf("analysis = %+v, want %s with %+v: %v", stored, status, segments, err)
	}
	got, err := c.GetPodcastSegmentAnalysisInputs(t.Context(), a.ID)
	if err != nil || string(got) != inputs {
		t.Fatalf("inputs = %s, want %s: %v", got, inputs, err)
	}
}

func TestPodcastProgressPublicationFencesOwnershipAndPreservesRetrySegments(t *testing.T) {
	is, ctx := is.New(t), t.Context()
	clients := podcastProcessingFixture(t, 2)
	c, peer := clients[0], clients[1]
	accept, reject := wantResult(t, true), wantResult(t, false)
	job, aggregate := linkedPodcastAggregate(t, c)
	segments := []PodcastSegment{
		{Category: "sponsor", StartMS: 1000, EndMS: 5000, EndCue: 1, Reason: "First core"},
		{Category: "sponsor", StartMS: 601000, EndMS: 605000, StartCue: 20, EndCue: 21, Reason: "Second core"},
	}
	const first, both = `{"confirmed_chunks":[0]}`, `{"confirmed_chunks":[0,1]}`
	accept(c.SetPodcastProcessingAnalysisInputs(ctx, job.ID, job.Token, aggregate.ID, []byte(first)))
	accept(c.PublishPodcastSegmentAnalysis(ctx, job.ID, job.Token, aggregate.ID, segments[:1]))
	checkAnalysis(t, peer, aggregate, PodcastSegmentRunning, segments[:1], first)

	// All three writes must respect the token, job link, episode and expiry.
	refuseWrites := func(token, id string) {
		t.Helper()
		reject(peer.SetPodcastProcessingAnalysisInputs(ctx, job.ID, token, id, []byte(`{"wrong":true}`)))
		reject(peer.PublishPodcastSegmentAnalysis(ctx, job.ID, token, id, segments[1:]))
		reject(peer.CompletePodcastProcessingAnalysis(ctx, job.ID, token, id, segments[1:]))
	}
	refuseWrites("wrong-owner", aggregate.ID)
	unlinked, _, err := c.AcquirePodcastSegmentAnalysis(ctx, job.VideoID, "unlinked", "url", job.Model, job.PromptVersion)
	is.NoErr(err)
	refuseWrites(job.Token, unlinked.ID)
	checkAnalysis(t, c, unlinked, PodcastSegmentRunning, nil, "{}")
	other, _, err := c.AcquirePodcastSegmentAnalysis(ctx, "episode-1", "other", "url", job.Model, job.PromptVersion)
	is.NoErr(err)
	accept(c.UpdatePodcastProcessingJob(ctx, job.ID, job.Token, "scanning", other.TranscriptHash, other.ID, 1200000))
	refuseWrites(job.Token, other.ID)
	checkAnalysis(t, c, other, PodcastSegmentRunning, nil, "{}")
	accept(c.UpdatePodcastProcessingJob(ctx, job.ID, job.Token, "scanning", aggregate.TranscriptHash, aggregate.ID, 1200000))
	_, err = c.conn.Exec(ctx, `UPDATE podcast_processing_jobs SET lease_until_ms = 0 WHERE id = ?`, job.ID)
	is.NoErr(err)
	refuseWrites(job.Token, aggregate.ID)
	checkAnalysis(t, c, aggregate, PodcastSegmentRunning, segments[:1], first)

	recovered := claimPodcastJob(t, peer, "replacement-owner")
	is.Equal(recovered.ID, job.ID)
	accept(peer.SetPodcastProcessingAnalysisInputs(ctx, job.ID, recovered.Token, aggregate.ID, []byte(both)))
	accept(peer.PublishPodcastSegmentAnalysis(ctx, job.ID, recovered.Token, aggregate.ID, segments))
	refuseWrites(job.Token, aggregate.ID)
	accept(peer.FinishPodcastProcessingJob(ctx, job.ID, recovered.Token, PodcastSegmentFailed, "later_chunk_failed"))
	refuseWrites(recovered.Token, aggregate.ID)
	_, err = c.EnqueuePodcastProcessingJob(ctx, job.VideoID, job.SourceKey, job.Model, job.PromptVersion)
	is.NoErr(err)
	checkAnalysis(t, peer, aggregate, PodcastSegmentRunning, segments, both)
	retry := claimPodcastJob(t, c, "retry-owner")
	accept(c.UpdatePodcastProcessingJob(ctx, retry.ID, retry.Token, "scanning", aggregate.TranscriptHash, aggregate.ID, 1200000))
	accept(c.PublishPodcastSegmentAnalysis(ctx, retry.ID, retry.Token, aggregate.ID, segments))
	accept(c.CompletePodcastProcessingAnalysis(ctx, retry.ID, retry.Token, aggregate.ID, segments))
	checkAnalysis(t, peer, aggregate, PodcastSegmentReady, segments, both)
}

func TestPodcastProgressPublicationRollsBackErrorsAndExpiryDuringReplacement(t *testing.T) {
	is, ctx := is.New(t), t.Context()
	clients := podcastProcessingFixture(t, 1)
	c, peer := clients[0], clients[1]
	accept, reject := wantResult(t, true), wantResult(t, false)
	job, a := linkedPodcastAggregate(t, c)
	first := []PodcastSegment{{Category: "sponsor", StartMS: 1000, EndMS: 2000, Reason: "Confirmed"}}
	accept(c.PublishPodcastSegmentAnalysis(ctx, job.ID, job.Token, a.ID, first))
	accept(c.SetPodcastProcessingAnalysisInputs(ctx, job.ID, job.Token, a.ID, nil))
	_, err := c.conn.Exec(ctx, `ALTER TABLE podcast_episode_segments ADD CONSTRAINT reject_segment CHECK (reason <> 'reject')`)
	is.NoErr(err)
	// Reject the replacement batch after the original segment has been deleted.
	replacement := []PodcastSegment{
		{Category: "sponsor", StartMS: 1000, EndMS: 2500, Reason: "Revised"},
		{Category: "sponsor", StartMS: 3000, EndMS: 4000, Reason: "reject"},
	}
	ok, err := peer.PublishPodcastSegmentAnalysis(ctx, job.ID, job.Token, a.ID, replacement)
	requireConstraint(t, err, "reject_segment")
	is.True(!ok)
	checkAnalysis(t, c, a, PodcastSegmentRunning, first, "{}")

	// Expire inside each transaction, between the initial ownership check and commit.
	_, err = c.conn.Unprepared(ctx, `CREATE FUNCTION expire_owner() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN UPDATE podcast_processing_jobs SET lease_until_ms = 0; RETURN NULL; END$$;
		CREATE TRIGGER expire_on_segment AFTER INSERT ON podcast_episode_segments FOR EACH ROW EXECUTE FUNCTION expire_owner();
		CREATE TRIGGER expire_on_input AFTER UPDATE OF input_json ON podcast_segment_analyses FOR EACH ROW EXECUTE FUNCTION expire_owner()`)
	is.NoErr(err)
	reject(peer.SetPodcastProcessingAnalysisInputs(ctx, job.ID, job.Token, a.ID, []byte(`{"expire":true}`)))
	reject(peer.PublishPodcastSegmentAnalysis(ctx, job.ID, job.Token, a.ID, replacement[:1]))
	reject(peer.CompletePodcastProcessingAnalysis(ctx, job.ID, job.Token, a.ID, replacement[:1]))
	checkAnalysis(t, c, a, PodcastSegmentRunning, first, "{}")
	accept(c.RenewPodcastProcessingJob(ctx, job.ID, job.Token, time.Minute))
}

func TestPodcastCoreScanCachesInvalidateContextAndRemainSeparateFromAggregate(t *testing.T) {
	is, ctx := is.New(t), t.Context()
	clients := podcastProcessingFixture(t, 1)
	c, peer := clients[0], clients[1]
	job, aggregate := linkedPodcastAggregate(t, c)
	canonical := []PodcastSegment{{Category: "sponsor", StartMS: 1000, EndMS: 2000, Reason: "Episode aggregate"}}
	wantResult(t, true)(c.PublishPodcastSegmentAnalysis(ctx, job.ID, job.Token, aggregate.ID, canonical))
	const scan = "scan:context-v1"
	core, acquired, err := c.AcquirePodcastSegmentAnalysis(ctx, job.VideoID, scan, "url", "model", "prompt")
	is.NoErr(err)
	is.True(acquired)
	const inputs = `{"kind":"chunk_scan","context_hash":"context-v1"}`
	is.NoErr(c.SetPodcastSegmentAnalysisInputs(ctx, core.ID, []byte(inputs)))
	segments := []PodcastSegment{{Category: "sponsor", StartMS: 601000, EndMS: 602000, StartText: "Sponsor", EndText: "End", Reason: "Core result"}}
	is.NoErr(c.CompletePodcastSegmentAnalysis(ctx, core.ID, PodcastSegmentReady, "", segments))
	duplicate, acquired, err := peer.AcquirePodcastSegmentAnalysis(ctx, job.VideoID, scan, "other-url", "model", "prompt")
	is.NoErr(err)
	is.True(!acquired && duplicate.ID == core.ID && duplicate.TranscriptURL == core.TranscriptURL)
	is.Equal(duplicate.Segments, segments)
	checkAnalysis(t, peer, core, PodcastSegmentReady, segments, inputs)
	is.True(IsErrNotFound(peer.SetPodcastSegmentAnalysisInputs(ctx, "missing", []byte(inputs))))
	_, err = peer.GetPodcastSegmentAnalysisInputs(ctx, "missing")
	is.True(IsErrNotFound(err))
	for _, input := range [][3]string{{"scan:context-v2", "model", "prompt"}, {scan, "new-model", "prompt"}, {scan, "model", "new-prompt"}} {
		_, err := peer.GetPodcastSegmentAnalysis(ctx, job.VideoID, input[0], input[1], input[2])
		is.True(IsErrNotFound(err))
	}
	latest, err := peer.GetLatestPodcastSegmentAnalysis(ctx, job.VideoID)
	is.NoErr(err)
	is.Equal(latest.ID, aggregate.ID)
	is.Equal(latest.Segments, canonical)
}

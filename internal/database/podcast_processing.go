package database

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.laravel.com/db"
)

// PodcastTranscriptContent is the complete, reusable transcript for a particular
// source metadata version. Publisher transcript metadata lives separately.
type PodcastTranscriptContent struct {
	VideoID, SourceKey, Source, SourceURL, ContentHash, Model string
	DurationMS                                                int
	CuesJSON, UsageJSON, InputJSON                            []byte
}

// PodcastSourceValidation records lightweight origin validators separately
// from the durable transcript, so a playback kickoff can revalidate cheaply.
type PodcastSourceValidation struct {
	VideoID, MetadataKey, Fingerprint string
	InputJSON                         []byte
	ValidatedAt                       time.Time
}

type PodcastProcessingJob struct {
	ID, VideoID, SourceKey, Model, PromptVersion, Status, Phase, Error, TranscriptHash, AnalysisID string
	DurationMS                                                                                     int
	Token                                                                                          string
}

type PodcastProcessingClient interface {
	GetPodcastTranscriptContent(context.Context, string, string) (PodcastTranscriptContent, error)
	SavePodcastTranscriptContent(context.Context, PodcastTranscriptContent) error
	GetPodcastSourceValidation(context.Context, string, string) (PodcastSourceValidation, error)
	SavePodcastSourceValidation(context.Context, PodcastSourceValidation) error
	SetPodcastSegmentAnalysisInputs(context.Context, string, []byte) error
	SetPodcastProcessingAnalysisInputs(context.Context, string, string, string, []byte) (bool, error)
	GetPodcastSegmentAnalysisInputs(context.Context, string) ([]byte, error)
	EnqueuePodcastProcessingJob(context.Context, string, string, string, string) (PodcastProcessingJob, error)
	GetPodcastProcessingJob(context.Context, string, string, string, string) (PodcastProcessingJob, error)
	ClaimPodcastProcessingJob(context.Context, string, time.Duration) (PodcastProcessingJob, bool, error)
	RenewPodcastProcessingJob(context.Context, string, string, time.Duration) (bool, error)
	UpdatePodcastProcessingJob(context.Context, string, string, string, string, string, int) (bool, error)
	PublishPodcastSegmentAnalysis(context.Context, string, string, string, []PodcastSegment) (bool, error)
	CompletePodcastProcessingAnalysis(context.Context, string, string, string, []PodcastSegment) (bool, error)
	FinishPodcastProcessingJob(context.Context, string, string, string, string) (bool, error)
	AcquirePodcastTranscriptionSlot(context.Context, string, time.Duration) (bool, error)
	ReleasePodcastTranscriptionSlot(context.Context, string) error
}

func (c *postgresClient) GetPodcastTranscriptContent(ctx context.Context, videoID, sourceKey string) (PodcastTranscriptContent, error) {
	return db.Table("podcast_transcript_contents").WhereEq("video_id", videoID).WhereEq("source_key", sourceKey).
		First[PodcastTranscriptContent](c.context(ctx))
}

func podcastJSON(data []byte) []byte {
	if len(data) == 0 {
		return []byte("{}")
	}
	return data
}

func (c *postgresClient) SavePodcastTranscriptContent(ctx context.Context, v PodcastTranscriptContent) error {
	_, err := db.Table("podcast_transcript_contents").Upsert(c.context(ctx), []db.Values{{
		"video_id": v.VideoID, "source_key": v.SourceKey, "source": v.Source, "source_url": v.SourceURL,
		"content_hash": v.ContentHash, "model": v.Model, "duration_ms": v.DurationMS, "cues_json": v.CuesJSON,
		"usage_json": podcastJSON(v.UsageJSON), "input_json": podcastJSON(v.InputJSON), "updated_at_ms": time.Now().UnixMilli(),
	}}, []string{"video_id", "source_key"}, nil)
	return err
}

func (c *postgresClient) GetPodcastSourceValidation(ctx context.Context, videoID, metadataKey string) (PodcastSourceValidation, error) {
	return db.Table("podcast_source_validations").WhereEq("video_id", videoID).WhereEq("metadata_key", metadataKey).
		First[PodcastSourceValidation](c.context(ctx))
}

func (c *postgresClient) SavePodcastSourceValidation(ctx context.Context, v PodcastSourceValidation) error {
	_, err := db.Exec(c.context(ctx), `INSERT INTO podcast_source_validations(video_id, metadata_key, fingerprint, input_json, validated_at)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(video_id, metadata_key) DO UPDATE SET
		 fingerprint = excluded.fingerprint, input_json = excluded.input_json, validated_at = excluded.validated_at
		WHERE excluded.validated_at >= podcast_source_validations.validated_at`,
		v.VideoID, v.MetadataKey, v.Fingerprint, podcastJSON(v.InputJSON), v.ValidatedAt.UTC())
	return err
}

func setPodcastSegmentAnalysisInputs(ctx context.Context, id string, inputs []byte) (int64, error) {
	return db.Table("podcast_segment_analyses").WhereEq("id", id).Update(ctx, db.Values{"input_json": podcastJSON(inputs)})
}

func (c *postgresClient) SetPodcastSegmentAnalysisInputs(ctx context.Context, id string, inputs []byte) error {
	changed, err := setPodcastSegmentAnalysisInputs(c.context(ctx), id, inputs)
	if err == nil && changed == 0 {
		return &db.NotFoundError{Table: "podcast_segment_analyses"}
	}
	return err
}

// SetPodcastProcessingAnalysisInputs writes aggregate provenance only while the
// caller still owns the live job linked to that analysis. Immutable per-core
// caches use SetPodcastSegmentAnalysisInputs instead.
func (c *postgresClient) SetPodcastProcessingAnalysisInputs(ctx context.Context, jobID, token, analysisID string, inputs []byte) (bool, error) {
	return c.withPodcastProcessingAnalysis(ctx, jobID, token, analysisID, func(ctx context.Context) error {
		_, err := setPodcastSegmentAnalysisInputs(ctx, analysisID, inputs)
		return err
	})
}

func (c *postgresClient) GetPodcastSegmentAnalysisInputs(ctx context.Context, id string) ([]byte, error) {
	return db.Table("podcast_segment_analyses").WhereEq("id", id).Value[[]byte](c.context(ctx), "input_json")
}

func (c *postgresClient) EnqueuePodcastProcessingJob(ctx context.Context, videoID, sourceKey, model, prompt string) (PodcastProcessingJob, error) {
	now := time.Now().UnixMilli()
	// Only this explicit enqueue operation retries terminal failures. Concurrent
	// callers retain the same job, including an active worker's token and lease.
	return db.SelectOne[PodcastProcessingJob](c.context(ctx), `INSERT INTO podcast_processing_jobs AS job
		(id, video_id, source_key, model, prompt_version, status, phase, error, transcript_hash, analysis_id, duration_ms, token, lease_until_ms, created_at_ms, updated_at_ms)
		VALUES (?, ?, ?, ?, ?, 'pending', 'queued', '', '', '', 0, '', 0, ?, ?)
		ON CONFLICT(video_id, source_key, model, prompt_version) DO UPDATE SET
		 status = CASE WHEN job.status IN ('failed', 'unavailable') THEN excluded.status ELSE job.status END,
		 phase = CASE WHEN job.status IN ('failed', 'unavailable') THEN excluded.phase ELSE job.phase END,
		 error = CASE WHEN job.status IN ('failed', 'unavailable') THEN excluded.error ELSE job.error END,
		 analysis_id = CASE WHEN job.status IN ('failed', 'unavailable') THEN excluded.analysis_id ELSE job.analysis_id END,
		 token = CASE WHEN job.status IN ('failed', 'unavailable') THEN excluded.token ELSE job.token END,
		 lease_until_ms = CASE WHEN job.status IN ('failed', 'unavailable') THEN excluded.lease_until_ms ELSE job.lease_until_ms END,
		 updated_at_ms = CASE WHEN job.status IN ('failed', 'unavailable') THEN excluded.updated_at_ms ELSE job.updated_at_ms END
		RETURNING *`, ensureID(""), videoID, sourceKey, model, prompt, now, now)
}

func (c *postgresClient) GetPodcastProcessingJob(ctx context.Context, videoID, sourceKey, model, prompt string) (PodcastProcessingJob, error) {
	return db.Table("podcast_processing_jobs").WhereEq("video_id", videoID).WhereEq("source_key", sourceKey).
		WhereEq("model", model).WhereEq("prompt_version", prompt).First[PodcastProcessingJob](c.context(ctx))
}

func podcastLeaseDeadline(token string, lease time.Duration) (int64, int64, error) {
	if token == "" || lease < time.Millisecond {
		return 0, 0, fmt.Errorf("podcast lease requires a nonempty token and duration of at least one millisecond")
	}
	now := time.Now().UnixMilli()
	return now, now + lease.Milliseconds(), nil
}

func (c *postgresClient) ClaimPodcastProcessingJob(ctx context.Context, token string, lease time.Duration) (PodcastProcessingJob, bool, error) {
	now, until, err := podcastLeaseDeadline(token, lease)
	if err != nil {
		return PodcastProcessingJob{}, false, err
	}
	// Claims serialize on an advisory lock, so replicas cannot exceed the two-job
	// limit. The candidate conditions are repeated on the locked row, because a
	// concurrent renewal may have extended its lease after the subquery ran.
	job, err := db.TransactionValue(c.context(ctx), func(ctx context.Context) (PodcastProcessingJob, error) {
		if _, err := db.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('podcast_processing_jobs', 0))`); err != nil {
			return PodcastProcessingJob{}, err
		}
		return db.SelectOne[PodcastProcessingJob](ctx, `UPDATE podcast_processing_jobs
			SET status = 'running', token = ?, lease_until_ms = ?, updated_at_ms = ?
			WHERE id = (SELECT id FROM podcast_processing_jobs
			 WHERE status = 'pending' OR (status = 'running' AND lease_until_ms <= ?)
			 ORDER BY created_at_ms, id LIMIT 1 FOR UPDATE SKIP LOCKED)
			AND (status = 'pending' OR (status = 'running' AND lease_until_ms <= ?))
			AND (SELECT COUNT(*) FROM podcast_processing_jobs WHERE status = 'running' AND lease_until_ms > ?) < 2
			RETURNING *`, token, until, now, now, now, now)
	})
	if db.IsNotFound(err) {
		return PodcastProcessingJob{}, false, nil
	}
	return job, err == nil, err
}

func (c *postgresClient) updateOwnedPodcastJob(ctx context.Context, id, token string, now int64, values db.Values) (bool, error) {
	values["updated_at_ms"] = now
	changed, err := db.Table("podcast_processing_jobs").WhereEq("id", id).WhereEq("status", PodcastSegmentRunning).
		WhereEq("token", token).Where("lease_until_ms", ">", now).Update(c.context(ctx), values)
	return changed > 0, err
}

func (c *postgresClient) RenewPodcastProcessingJob(ctx context.Context, id, token string, lease time.Duration) (bool, error) {
	now, until, err := podcastLeaseDeadline(token, lease)
	if err != nil {
		return false, err
	}
	return c.updateOwnedPodcastJob(ctx, id, token, now, db.Values{"lease_until_ms": until})
}

func (c *postgresClient) UpdatePodcastProcessingJob(ctx context.Context, id, token, phase, hash, analysisID string, durationMS int) (bool, error) {
	return c.updateOwnedPodcastJob(ctx, id, token, time.Now().UnixMilli(), db.Values{
		"phase": phase, "transcript_hash": hash, "analysis_id": analysisID, "duration_ms": durationMS,
	})
}

// PublishPodcastSegmentAnalysis replaces the job's aggregate with the complete
// accumulated, validated canonical slice. Chunk scan caches remain separate
// analyses. Every replacement is fenced by the job's active owner and link.
func (c *postgresClient) PublishPodcastSegmentAnalysis(ctx context.Context, jobID, token, analysisID string, segments []PodcastSegment) (bool, error) {
	return c.writePodcastProcessingAnalysis(ctx, jobID, token, analysisID, segments, PodcastSegmentRunning)
}

// CompletePodcastProcessingAnalysis commits the final aggregate and ready state
// under the same ownership fence as partial publication. The job remains owned
// until FinishPodcastProcessingJob records its terminal status.
func (c *postgresClient) CompletePodcastProcessingAnalysis(ctx context.Context, jobID, token, analysisID string, segments []PodcastSegment) (bool, error) {
	return c.writePodcastProcessingAnalysis(ctx, jobID, token, analysisID, segments, PodcastSegmentReady)
}

func (c *postgresClient) writePodcastProcessingAnalysis(ctx context.Context, jobID, token, analysisID string, segments []PodcastSegment, status string) (bool, error) {
	return c.withPodcastProcessingAnalysis(ctx, jobID, token, analysisID, func(ctx context.Context) error {
		now := time.Now()
		var completedAt any
		if status == PodcastSegmentReady {
			completedAt = now
		}
		return replacePodcastSegments(ctx, analysisID, db.Values{
			"status": status, "error": nil, "completed_at": completedAt, "updated_at": now,
		}, segments)
	})
}

// Lock the linked job before writing and recheck database time before commit.
// Either failed fence must roll back the entire write, not just report false.
func (c *postgresClient) withPodcastProcessingAnalysis(ctx context.Context, jobID, token, analysisID string, write func(context.Context) error) (bool, error) {
	lost := errors.New("podcast analysis ownership lost")
	fence := func(ctx context.Context) error {
		now := db.Raw(`(extract(epoch from clock_timestamp()) * 1000)::bigint`)
		analysis := db.Table("podcast_segment_analyses").WhereEq("id", analysisID).
			WhereColumn("video_id", "=", "podcast_processing_jobs.video_id")
		changed, err := db.Table("podcast_processing_jobs").WhereEq("id", jobID).WhereEq("status", PodcastSegmentRunning).
			WhereEq("token", token).WhereEq("analysis_id", analysisID).WhereGt("lease_until_ms", now).
			WhereExists(analysis).Update(ctx, db.Values{"updated_at_ms": now})
		if err == nil && changed == 0 {
			return lost
		}
		return err
	}
	err := db.Transaction(c.context(ctx), func(ctx context.Context) error {
		if err := fence(ctx); err != nil {
			return err
		}
		if err := write(ctx); err != nil {
			return err
		}
		return fence(ctx)
	})
	if err == lost {
		return false, nil
	}
	return err == nil, err
}

func (c *postgresClient) FinishPodcastProcessingJob(ctx context.Context, id, token, status, failure string) (bool, error) {
	if status != PodcastSegmentReady && status != PodcastSegmentFailed && status != PodcastSegmentUnavailable {
		return false, fmt.Errorf("invalid terminal podcast processing status %q", status)
	}
	return c.updateOwnedPodcastJob(ctx, id, token, time.Now().UnixMilli(), db.Values{
		"status": status, "phase": status, "error": failure, "token": "", "lease_until_ms": 0,
	})
}

// AcquirePodcastTranscriptionSlot also renews a slot held by this token. Tokens
// must be unique per request; callers can renew during a long transcription.
func (c *postgresClient) AcquirePodcastTranscriptionSlot(ctx context.Context, token string, lease time.Duration) (bool, error) {
	now, until, err := podcastLeaseDeadline(token, lease)
	if err != nil {
		return false, err
	}
	// The four-slot limit holds across replicas because acquisitions serialize.
	var acquired bool
	err = db.Transaction(c.context(ctx), func(ctx context.Context) error {
		if _, err := db.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('podcast_transcription_slots', 0))`); err != nil {
			return err
		}
		if _, err := db.Table("podcast_transcription_slots").Where("lease_until_ms", "<=", now).Delete(ctx); err != nil {
			return err
		}
		result, err := db.Exec(ctx, `INSERT INTO podcast_transcription_slots(token, lease_until_ms)
			SELECT ?::text, ?::bigint WHERE (SELECT COUNT(*) FROM podcast_transcription_slots WHERE lease_until_ms > ?) < 4
			 OR EXISTS (SELECT 1 FROM podcast_transcription_slots WHERE token = ? AND lease_until_ms > ?)
			ON CONFLICT(token) DO UPDATE SET lease_until_ms = excluded.lease_until_ms`, token, until, now, token, now)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		acquired = n > 0
		return err
	})
	return acquired, err
}

func (c *postgresClient) ReleasePodcastTranscriptionSlot(ctx context.Context, token string) error {
	_, err := db.Table("podcast_transcription_slots").WhereEq("token", token).Delete(c.context(ctx))
	return err
}

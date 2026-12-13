package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/lucsky/cuid"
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
	var v PodcastTranscriptContent
	err := c.db.QueryRowContext(ctx, `SELECT video_id, source_key, source, source_url, content_hash, model, duration_ms, cues_json, usage_json, input_json
		FROM podcast_transcript_contents WHERE video_id = $1 AND source_key = $2`, videoID, sourceKey).
		Scan(&v.VideoID, &v.SourceKey, &v.Source, &v.SourceURL, &v.ContentHash, &v.Model, &v.DurationMS, &v.CuesJSON, &v.UsageJSON, &v.InputJSON)
	return v, err
}

func (c *postgresClient) SavePodcastTranscriptContent(ctx context.Context, v PodcastTranscriptContent) error {
	usage := v.UsageJSON
	if len(usage) == 0 {
		usage = []byte("{}")
	}
	inputs := v.InputJSON
	if len(inputs) == 0 {
		inputs = []byte("{}")
	}
	_, err := c.db.ExecContext(ctx, `INSERT INTO podcast_transcript_contents
		(video_id, source_key, source, source_url, content_hash, model, duration_ms, cues_json, usage_json, input_json, updated_at_ms)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
		ON CONFLICT(video_id, source_key) DO UPDATE SET
		 source = excluded.source, source_url = excluded.source_url, content_hash = excluded.content_hash,
		 model = excluded.model, duration_ms = excluded.duration_ms, cues_json = excluded.cues_json,
		 usage_json = excluded.usage_json, input_json = excluded.input_json, updated_at_ms = excluded.updated_at_ms`,
		v.VideoID, v.SourceKey, v.Source, v.SourceURL, v.ContentHash, v.Model, v.DurationMS, v.CuesJSON, usage, inputs, time.Now().UnixMilli())
	return err
}

func (c *postgresClient) GetPodcastSourceValidation(ctx context.Context, videoID, metadataKey string) (PodcastSourceValidation, error) {
	var v PodcastSourceValidation
	err := c.db.QueryRowContext(ctx, `SELECT video_id, metadata_key, fingerprint, input_json, validated_at
		FROM podcast_source_validations WHERE video_id = $1 AND metadata_key = $2`, videoID, metadataKey).
		Scan(&v.VideoID, &v.MetadataKey, &v.Fingerprint, &v.InputJSON, &v.ValidatedAt)
	return v, err
}

func (c *postgresClient) SavePodcastSourceValidation(ctx context.Context, v PodcastSourceValidation) error {
	inputs := v.InputJSON
	if len(inputs) == 0 {
		inputs = []byte("{}")
	}
	_, err := c.db.ExecContext(ctx, `INSERT INTO podcast_source_validations(video_id, metadata_key, fingerprint, input_json, validated_at)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT(video_id, metadata_key) DO UPDATE SET
		 fingerprint = excluded.fingerprint, input_json = excluded.input_json, validated_at = excluded.validated_at
		WHERE excluded.validated_at >= podcast_source_validations.validated_at`,
		v.VideoID, v.MetadataKey, v.Fingerprint, inputs, v.ValidatedAt.UTC())
	return err
}

func (c *postgresClient) SetPodcastSegmentAnalysisInputs(ctx context.Context, id string, inputs []byte) error {
	if len(inputs) == 0 {
		inputs = []byte("{}")
	}
	changed, err := podcastProcessingChanged(c.db.ExecContext(ctx, `UPDATE podcast_segment_analyses SET input_json = $1 WHERE id = $2`, inputs, id))
	if err == nil && !changed {
		return sql.ErrNoRows
	}
	return err
}

// SetPodcastProcessingAnalysisInputs writes aggregate provenance only while the
// caller still owns the live job linked to that analysis. Immutable per-core
// caches use SetPodcastSegmentAnalysisInputs instead.
func (c *postgresClient) SetPodcastProcessingAnalysisInputs(ctx context.Context, jobID, token, analysisID string, inputs []byte) (bool, error) {
	if len(inputs) == 0 {
		inputs = []byte("{}")
	}
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if owned, err := fencePodcastProcessingAnalysis(ctx, tx, jobID, token, analysisID); err != nil || !owned {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE podcast_segment_analyses SET input_json = $1 WHERE id = $2`, inputs, analysisID); err != nil {
		return false, err
	}
	if owned, err := fencePodcastProcessingAnalysis(ctx, tx, jobID, token, analysisID); err != nil || !owned {
		return false, err
	}
	err = tx.Commit()
	return err == nil, err
}

func (c *postgresClient) GetPodcastSegmentAnalysisInputs(ctx context.Context, id string) ([]byte, error) {
	var inputs []byte
	err := c.db.QueryRowContext(ctx, `SELECT input_json FROM podcast_segment_analyses WHERE id = $1`, id).Scan(&inputs)
	return inputs, err
}

const podcastProcessingJobColumns = `id, video_id, source_key, model, prompt_version, status, phase, error, transcript_hash, analysis_id, duration_ms, token`

func scanPodcastProcessingJob(row *sql.Row) (PodcastProcessingJob, error) {
	var v PodcastProcessingJob
	err := row.Scan(&v.ID, &v.VideoID, &v.SourceKey, &v.Model, &v.PromptVersion, &v.Status, &v.Phase,
		&v.Error, &v.TranscriptHash, &v.AnalysisID, &v.DurationMS, &v.Token)
	return v, err
}

func (c *postgresClient) EnqueuePodcastProcessingJob(ctx context.Context, videoID, sourceKey, model, prompt string) (PodcastProcessingJob, error) {
	now := time.Now().UnixMilli()
	// Only this explicit enqueue operation retries terminal failures. Concurrent
	// callers retain the same job, including an active worker's token and lease.
	return scanPodcastProcessingJob(c.db.QueryRowContext(ctx, `INSERT INTO podcast_processing_jobs
		(id, video_id, source_key, model, prompt_version, status, phase, error, transcript_hash, analysis_id, duration_ms, token, lease_until_ms, created_at_ms, updated_at_ms)
		VALUES ($1, $2, $3, $4, $5, 'pending', 'queued', '', '', '', 0, '', 0, $6, $7)
		ON CONFLICT(video_id, source_key, model, prompt_version) DO UPDATE SET
		 status = CASE WHEN podcast_processing_jobs.status IN ('failed', 'unavailable') THEN 'pending' ELSE podcast_processing_jobs.status END,
		 phase = CASE WHEN podcast_processing_jobs.status IN ('failed', 'unavailable') THEN 'queued' ELSE podcast_processing_jobs.phase END,
		 error = CASE WHEN podcast_processing_jobs.status IN ('failed', 'unavailable') THEN '' ELSE podcast_processing_jobs.error END,
		 analysis_id = CASE WHEN podcast_processing_jobs.status IN ('failed', 'unavailable') THEN '' ELSE podcast_processing_jobs.analysis_id END,
		 token = CASE WHEN podcast_processing_jobs.status IN ('failed', 'unavailable') THEN '' ELSE podcast_processing_jobs.token END,
		 lease_until_ms = CASE WHEN podcast_processing_jobs.status IN ('failed', 'unavailable') THEN 0 ELSE podcast_processing_jobs.lease_until_ms END,
		 updated_at_ms = CASE WHEN podcast_processing_jobs.status IN ('failed', 'unavailable') THEN excluded.updated_at_ms ELSE podcast_processing_jobs.updated_at_ms END
		RETURNING `+podcastProcessingJobColumns, cuid.New(), videoID, sourceKey, model, prompt, now, now))
}

func (c *postgresClient) GetPodcastProcessingJob(ctx context.Context, videoID, sourceKey, model, prompt string) (PodcastProcessingJob, error) {
	return scanPodcastProcessingJob(c.db.QueryRowContext(ctx, `SELECT `+podcastProcessingJobColumns+`
		FROM podcast_processing_jobs WHERE video_id = $1 AND source_key = $2 AND model = $3 AND prompt_version = $4`,
		videoID, sourceKey, model, prompt))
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
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return PodcastProcessingJob{}, false, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('podcast_processing_jobs', 0))`); err != nil {
		return PodcastProcessingJob{}, false, err
	}
	v, err := scanPodcastProcessingJob(tx.QueryRowContext(ctx, `UPDATE podcast_processing_jobs
		SET status = 'running', token = $1, lease_until_ms = $2, updated_at_ms = $3
		WHERE id = (SELECT id FROM podcast_processing_jobs
		 WHERE status = 'pending' OR (status = 'running' AND lease_until_ms <= $4)
		 ORDER BY created_at_ms, id LIMIT 1 FOR UPDATE SKIP LOCKED)
		AND (status = 'pending' OR (status = 'running' AND lease_until_ms <= $4))
		AND (SELECT COUNT(*) FROM podcast_processing_jobs WHERE status = 'running' AND lease_until_ms > $5) < 2
		RETURNING `+podcastProcessingJobColumns, token, until, now, now, now))
	if errors.Is(err, sql.ErrNoRows) {
		return PodcastProcessingJob{}, false, nil
	}
	if err != nil {
		return PodcastProcessingJob{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return PodcastProcessingJob{}, false, err
	}
	return v, true, nil
}

func (c *postgresClient) RenewPodcastProcessingJob(ctx context.Context, id, token string, lease time.Duration) (bool, error) {
	now, until, err := podcastLeaseDeadline(token, lease)
	if err != nil {
		return false, err
	}
	return podcastProcessingChanged(c.db.ExecContext(ctx, `UPDATE podcast_processing_jobs SET lease_until_ms = $1, updated_at_ms = $2
		WHERE id = $3 AND status = 'running' AND token = $4 AND lease_until_ms > $5`, until, now, id, token, now))
}

func (c *postgresClient) UpdatePodcastProcessingJob(ctx context.Context, id, token, phase, hash, analysisID string, durationMS int) (bool, error) {
	now := time.Now().UnixMilli()
	return podcastProcessingChanged(c.db.ExecContext(ctx, `UPDATE podcast_processing_jobs
		SET phase = $1, transcript_hash = $2, analysis_id = $3, duration_ms = $4, updated_at_ms = $5
		WHERE id = $6 AND status = 'running' AND token = $7 AND lease_until_ms > $8`,
		phase, hash, analysisID, durationMS, now, id, token, now))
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
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	// The first operation locks the job row before reading any state, which
	// fences out claims of an expiring lease until commit. Database time is
	// evaluated after acquiring that lock, and again before commit, so neither
	// lock contention nor a lengthy replacement bypasses expiry.
	if owned, err := fencePodcastProcessingAnalysis(ctx, tx, jobID, token, analysisID); err != nil || !owned {
		return false, err
	}
	var videoID string
	if err := tx.QueryRowContext(ctx, `SELECT video_id FROM podcast_segment_analyses WHERE id = $1`, analysisID).Scan(&videoID); err != nil {
		return false, err
	}
	now := time.Now()
	var completedAt any
	if status == PodcastSegmentReady {
		completedAt = now
	}
	if _, err := tx.ExecContext(ctx, `UPDATE podcast_segment_analyses
		SET status = $1, error = NULL, completed_at = $2, updated_at = $3 WHERE id = $4`, status, completedAt, now, analysisID); err != nil {
		return false, err
	}
	if err := replacePodcastSegments(ctx, tx, analysisID, videoID, segments); err != nil {
		return false, err
	}
	if owned, err := fencePodcastProcessingAnalysis(ctx, tx, jobID, token, analysisID); err != nil || !owned {
		return false, err
	}
	err = tx.Commit()
	return err == nil, err
}

func fencePodcastProcessingAnalysis(ctx context.Context, tx *sql.Tx, jobID, token, analysisID string) (bool, error) {
	const nowSQL = `(extract(epoch from clock_timestamp()) * 1000)::bigint`
	return podcastProcessingChanged(tx.ExecContext(ctx, `UPDATE podcast_processing_jobs
		SET updated_at_ms = `+nowSQL+`
		WHERE id = $1 AND status = 'running' AND token = $2 AND analysis_id = $3 AND lease_until_ms > `+nowSQL+`
		AND EXISTS (SELECT 1 FROM podcast_segment_analyses
		 WHERE id = $4 AND video_id = podcast_processing_jobs.video_id)`, jobID, token, analysisID, analysisID))
}

func (c *postgresClient) FinishPodcastProcessingJob(ctx context.Context, id, token, status, failure string) (bool, error) {
	if status != PodcastSegmentReady && status != PodcastSegmentFailed && status != PodcastSegmentUnavailable {
		return false, fmt.Errorf("invalid terminal podcast processing status %q", status)
	}
	now := time.Now().UnixMilli()
	return podcastProcessingChanged(c.db.ExecContext(ctx, `UPDATE podcast_processing_jobs
		SET status = $1, phase = $2, error = $3, token = '', lease_until_ms = 0, updated_at_ms = $4
		WHERE id = $5 AND status = 'running' AND token = $6 AND lease_until_ms > $7`, status, status, failure, now, id, token, now))
}

func podcastProcessingChanged(result sql.Result, err error) (bool, error) {
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n > 0, err
}

// AcquirePodcastTranscriptionSlot also renews a slot held by this token. Tokens
// must be unique per request; callers can renew during a long transcription.
func (c *postgresClient) AcquirePodcastTranscriptionSlot(ctx context.Context, token string, lease time.Duration) (bool, error) {
	now, until, err := podcastLeaseDeadline(token, lease)
	if err != nil {
		return false, err
	}
	// The four-slot limit holds across replicas because acquisitions serialize.
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('podcast_transcription_slots', 0))`); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM podcast_transcription_slots WHERE lease_until_ms <= $1`, now); err != nil {
		return false, err
	}
	acquired, err := podcastProcessingChanged(tx.ExecContext(ctx, `INSERT INTO podcast_transcription_slots(token, lease_until_ms)
		SELECT $1::text, $2::bigint WHERE (SELECT COUNT(*) FROM podcast_transcription_slots WHERE lease_until_ms > $3) < 4
		 OR EXISTS (SELECT 1 FROM podcast_transcription_slots WHERE token = $4 AND lease_until_ms > $5)
		ON CONFLICT(token) DO UPDATE SET lease_until_ms = excluded.lease_until_ms`, token, until, now, token, now))
	if err != nil {
		return false, err
	}
	return acquired, tx.Commit()
}

func (c *postgresClient) ReleasePodcastTranscriptionSlot(ctx context.Context, token string) error {
	_, err := c.db.ExecContext(ctx, `DELETE FROM podcast_transcription_slots WHERE token = $1`, token)
	return err
}

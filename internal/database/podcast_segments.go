package database

import (
	"context"
	"database/sql"
	"time"

	"github.com/aarondl/null/v9"
	"go.laravel.com/db"
)

const (
	PodcastSegmentPending     = "pending"
	PodcastSegmentRunning     = "running"
	PodcastSegmentReady       = "ready"
	PodcastSegmentFailed      = "failed"
	PodcastSegmentUnavailable = "unavailable"
	PodcastSegmentSourceLLM   = "transcript_llm"
)

type PodcastTranscript struct{ VideoID, URL, MIMEType, Language, Rel string }
type PodcastSegment struct {
	Category, StartText, EndText, Reason, Brand string
	StartMS, EndMS, StartCue, EndCue            int
}
type PodcastSegmentAnalysis struct {
	ID, VideoID, TranscriptHash, TranscriptURL, Model, PromptVersion, Status, Error string
	StartedAt, CompletedAt                                                          null.Time
	Segments                                                                        []PodcastSegment `db:"-"`
}

type PodcastSegmentsClient interface {
	UpsertPodcastTranscript(context.Context, PodcastTranscript) error
	DeletePodcastTranscript(context.Context, string) error
	GetPodcastTranscript(context.Context, string) (PodcastTranscript, error)
	GetPodcastSegmentAnalysis(context.Context, string, string, string, string) (PodcastSegmentAnalysis, error)
	AcquirePodcastSegmentAnalysis(context.Context, string, string, string, string, string) (PodcastSegmentAnalysis, bool, error)
	CompletePodcastSegmentAnalysis(context.Context, string, string, string, []PodcastSegment) error
	GetLatestPodcastSegmentAnalysis(context.Context, string) (PodcastSegmentAnalysis, error)
}

func (c *postgresClient) UpsertPodcastTranscript(ctx context.Context, s PodcastTranscript) error {
	_, err := db.Table("podcast_episode_transcripts").Upsert(c.context(ctx), []db.Values{{
		"video_id": s.VideoID, "url": s.URL, "mime_type": s.MIMEType,
		"language": s.Language, "rel": s.Rel, "updated_at": time.Now(),
	}}, []string{"video_id"}, nil)
	return err
}

func (c *postgresClient) GetPodcastTranscript(ctx context.Context, videoID string) (PodcastTranscript, error) {
	return db.Table("podcast_episode_transcripts").WhereEq("video_id", videoID).
		Select("video_id", "url", "mime_type").
		SelectRaw("COALESCE(language, '') AS language, COALESCE(rel, '') AS rel").
		First[PodcastTranscript](c.context(ctx))
}

func (c *postgresClient) DeletePodcastTranscript(ctx context.Context, videoID string) error {
	_, err := db.Table("podcast_episode_transcripts").WhereEq("video_id", videoID).Delete(c.context(ctx))
	return err
}

func (c *postgresClient) analysis(ctx context.Context, query *db.Query) (PodcastSegmentAnalysis, error) {
	ctx = c.context(ctx)
	a, err := query.Select("id", "video_id", "transcript_hash", "transcript_url", "model", "prompt_version", "status", "started_at", "completed_at").
		SelectRaw("COALESCE(error, '') AS error").First[PodcastSegmentAnalysis](ctx)
	if err != nil {
		return PodcastSegmentAnalysis{}, err
	}
	err = db.Table("podcast_episode_segments").WhereEq("analysis_id", a.ID).OrderBy("position").
		Select("category", "start_ms", "end_ms", "start_cue", "end_cue", "start_text", "end_text", "reason").
		SelectRaw("COALESCE(brand, '') AS brand").GetInto(ctx, &a.Segments)
	if err != nil {
		return PodcastSegmentAnalysis{}, err
	}
	return a, nil
}

func (c *postgresClient) GetPodcastSegmentAnalysis(ctx context.Context, videoID, hash, model, prompt string) (PodcastSegmentAnalysis, error) {
	return c.analysis(ctx, db.Table("podcast_segment_analyses").WhereEq("video_id", videoID).
		WhereEq("transcript_hash", hash).WhereEq("model", model).WhereEq("prompt_version", prompt))
}

func (c *postgresClient) GetLatestPodcastSegmentAnalysis(ctx context.Context, videoID string) (PodcastSegmentAnalysis, error) {
	linkedJob := db.Table("podcast_processing_jobs").
		WhereColumn("analysis_id", "=", "podcast_segment_analyses.id").
		WhereColumn("podcast_processing_jobs.video_id", "=", "podcast_segment_analyses.video_id")
	return c.analysis(ctx, db.Table("podcast_segment_analyses").WhereEq("video_id", videoID).
		WhereExists(linkedJob).OrderByDesc("created_at"))
}

func (c *postgresClient) AcquirePodcastSegmentAnalysis(ctx context.Context, videoID, hash, url, model, prompt string) (PodcastSegmentAnalysis, bool, error) {
	now := time.Now()
	id := ensureID("")
	// Claim a new analysis atomically without resetting another worker's progress.
	inserted, err := db.Table("podcast_segment_analyses").Upsert(c.context(ctx), []db.Values{{
		"id": id, "video_id": videoID, "transcript_hash": hash, "transcript_url": url,
		"model": model, "prompt_version": prompt, "status": PodcastSegmentRunning,
		"started_at": now, "created_at": now, "updated_at": now,
	}}, []string{"video_id", "transcript_hash", "model", "prompt_version"}, []string{})
	if err != nil {
		return PodcastSegmentAnalysis{}, false, err
	}
	if inserted == 0 {
		a, err := c.GetPodcastSegmentAnalysis(ctx, videoID, hash, model, prompt)
		return a, false, err
	}
	return PodcastSegmentAnalysis{
		ID: id, VideoID: videoID, TranscriptHash: hash, TranscriptURL: url, Model: model,
		PromptVersion: prompt, Status: PodcastSegmentRunning, StartedAt: null.TimeFrom(now),
	}, true, nil
}

func (c *postgresClient) CompletePodcastSegmentAnalysis(ctx context.Context, id, status, failure string, segments []PodcastSegment) error {
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var videoID string
	err = tx.QueryRowContext(ctx, `UPDATE podcast_segment_analyses
		SET status = $1, error = $2, completed_at = $3, updated_at = $3
		WHERE id = $4 RETURNING video_id`, status, failure, time.Now(), id).Scan(&videoID)
	if err != nil {
		return err
	}
	if err := replacePodcastSegments(ctx, tx, id, videoID, segments); err != nil {
		return err
	}
	return tx.Commit()
}

func replacePodcastSegments(ctx context.Context, tx *sql.Tx, analysisID, videoID string, segments []PodcastSegment) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM podcast_episode_segments WHERE analysis_id = $1`, analysisID); err != nil {
		return err
	}
	for i, s := range segments {
		_, err := tx.ExecContext(ctx, `INSERT INTO podcast_episode_segments
			(id, video_id, analysis_id, source, position, category, start_ms, end_ms,
			 start_cue, end_cue, start_text, end_text, reason, brand)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)`,
			ensureID(""), videoID, analysisID, PodcastSegmentSourceLLM, i, s.Category, s.StartMS, s.EndMS,
			s.StartCue, s.EndCue, s.StartText, s.EndText, s.Reason, s.Brand)
		if err != nil {
			return err
		}
	}
	return nil
}

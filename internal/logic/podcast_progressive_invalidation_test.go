package logic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/cufee/feedlr-yt/internal/database"
	"github.com/matryer/is"
)

func progressiveInvalidationInputs(t *testing.T, l *Library) map[string]json.RawMessage {
	t.Helper()
	check, ctx := is.New(t), t.Context()
	job, err := l.DB.GetPodcastProcessingJob(ctx, "episode", podcastEpisode(t, l).jobKey, l.Podcasts.model, podcastSegmentsPromptVersion)
	check.NoErr(err)
	data, err := l.DB.GetPodcastSegmentAnalysisInputs(ctx, job.AnalysisID)
	check.NoErr(err)
	var inputs map[string]json.RawMessage
	check.NoErr(json.Unmarshal(data, &inputs))
	return inputs
}

type podcastFirstChunk struct {
	database.Client
	linked    bool
	committed chan struct{}
}

func (db *podcastFirstChunk) UpdatePodcastProcessingJob(ctx context.Context, id, token, phase, hash, analysis string, duration int) (bool, error) {
	ok, err := db.Client.UpdatePodcastProcessingJob(ctx, id, token, phase, hash, analysis, duration)
	// First update links the analysis, even when a retry already has a duration.
	if ok && db.linked && duration > 0 && db.committed != nil {
		close(db.committed)
		db.committed = nil
	}
	db.linked = ok
	return ok, err
}

func TestProgressivePartialRetry(t *testing.T) {
	for _, tc := range []struct {
		name, hash               string
		partial, retained, final int
		scans                    int32
	}{
		{"same bytes", "fixture", 1, 1, 3, 3},
		{"changed outside sampled bytes", "replacement", 1, 0, 3, 4},
		{"silence before speech", "fixture", 0, 0, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			check := is.New(t)
			l := podcastLogicFixture(t)
			chunks, content := progressiveFixtureChunks(t, 3)
			if tc.partial == 0 {
				chunks[0].Cues, chunks[1].Cues = []transcriptCue{}, []transcriptCue{}
				chunks[2].Cues[0].Index = 0
			}
			var scans, extracted atomic.Int32
			p := podcastProcessor{Library: l, extractSponsors: func(context.Context, string) string { extracted.Add(1); return `["Acme"]` }}
			p.scanChunk = func(_ context.Context, in podcastScanInput, notes, _ string, publish func(podcastScanPiece) error) ([]podcastScanPiece, error) {
				scans.Add(1)
				if notes != `["Acme"]` {
					t.Errorf("speech used placeholder hints: %s", notes)
				}
				return publishOwnedSponsor(in, publish)
			}
			p.generateChunks = func(_ context.Context, _ database.Client, _ podcastInput, ready func(podcastTranscriptChunk) error) (database.PodcastTranscriptContent, error) {
				for _, chunk := range chunks[:2] {
					if err := ready(chunk); err != nil {
						return content, err
					}
				}
				return content, processingError("transcription_failed", errors.New("tail unavailable"))
			}
			p.run(progressiveClaim(t, l))
			s := podcastStatus(t, l, "failed")
			check.True(!s.TranscriptReady && s.Error == "transcription_failed" && s.Source == "generated")
			check.Equal(len(s.Segments), tc.partial)
			before := progressiveInvalidationInputs(t, l)
			if tc.partial == 0 {
				check.True(before["explicit_sponsors"] == nil)
			} else {
				var proofs map[string]json.RawMessage
				check.NoErr(json.Unmarshal(before["generation_contexts"], &proofs))
				check.Equal(len(proofs), 1)
			}
			var cues []transcriptCue
			content.InputJSON = fmt.Appendf(nil, `{"audio_sha256":%q}`, tc.hash)
			for i := range chunks {
				chunks[i].InputJSON = content.InputJSON
				if tc.hash != "fixture" {
					chunks[i].Cues[0].Text = fmt.Sprintf("New offer %d.", i)
				}
				cues = append(cues, chunks[i].Cues...)
			}
			content.CuesJSON, _ = json.Marshal(cues)
			committed, release := make(chan struct{}), make(chan struct{})
			l.DB = &podcastFirstChunk{Client: l.DB, committed: committed}
			p.generateChunks = func(_ context.Context, _ database.Client, _ podcastInput, ready func(podcastTranscriptChunk) error) (database.PodcastTranscriptContent, error) {
				for i, c := range chunks {
					if i == 1 {
						<-release
					}
					if err := ready(c); err != nil {
						return content, err
					}
				}
				return content, nil
			}
			runUntilPodcastSignal(t, &p, committed, release, func() {
				s := podcastStatus(t, l, "running")
				check.True(s.Phase == "preparing" && !s.TranscriptReady && s.Error == "")
				check.Equal(len(s.Segments), tc.retained)
				check.Equal(scans.Load(), int32(tc.partial))
				check.Equal(extracted.Load(), int32(tc.partial))
				blocked := progressiveInvalidationInputs(t, l)
				if tc.hash != "fixture" {
					for _, key := range []string{"generation_contexts", "chunk_scans", "complete_transcript_inputs", "transcript_content_sha256"} {
						if blocked[key] != nil {
							t.Errorf("stale %s: %s", key, blocked[key])
						}
					}
				} else {
					check.Equal(blocked["generation_contexts"], before["generation_contexts"])
				}
			})
			s = podcastStatus(t, l, "ready")
			check.True(s.TranscriptReady && s.Error == "")
			check.Equal(len(s.Segments), tc.final)
			check.Equal(scans.Load(), tc.scans)
			check.Equal(extracted.Load(), int32(1))
			for i, segment := range s.Segments {
				check.Equal(segment.StartText, cues[i].Text)
			}
			final := progressiveInvalidationInputs(t, l)
			check.Equal(string(final["explicit_sponsors"]), `["Acme"]`)
			check.Equal(string(final["transcript_content_sha256"]), fmt.Sprintf("%q", podcastSHA256(content.CuesJSON)))
			var complete podcastChunkInputs
			check.NoErr(json.Unmarshal(final["complete_transcript_inputs"], &complete))
			check.Equal(complete.AudioHash, tc.hash)
		})
	}
}

func TestProgressiveSilentEpisodeMakesNoSponsorProviderCalls(t *testing.T) {
	l := podcastLogicFixture(t)
	_, content := progressiveFixtureChunks(t, 2)
	content.CuesJSON = []byte("[]")
	p := podcastProcessor{Library: l, generate: func(context.Context, database.Client, podcastInput) (database.PodcastTranscriptContent, error) {
		return content, nil
	},
		extractSponsors: func(context.Context, string) string { t.Error("extracted hints for silence"); return "" },
		scanChunk: func(context.Context, podcastScanInput, string, string, func(podcastScanPiece) error) ([]podcastScanPiece, error) {
			return nil, errors.New("scanned silence")
		},
	}
	p.run(progressiveClaim(t, l))
	s := podcastStatus(t, l, "ready")
	if len(s.Segments) != 0 || !s.TranscriptReady || s.DurationMS != 1200000 {
		t.Fatalf("silent episode: %+v", s)
	}
}

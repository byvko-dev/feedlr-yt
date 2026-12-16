package logic

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/cufee/feedlr-yt/internal/api/openrouter"
	"github.com/cufee/feedlr-yt/internal/database"
	"github.com/cufee/feedlr-yt/tests/mock"
	"github.com/matryer/is"
)

func TestPodcastTranscriptionChunkCacheRecovery(t *testing.T) {
	for _, bin := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skip(err)
		}
	}
	check, ctx := is.New(t), t.Context()
	l := podcastLogicFixture(t)
	input := podcastEpisode(t, l)
	path := filepath.Join(t.TempDir(), "source.flac")
	cmd := exec.CommandContext(ctx, "ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i", "anullsrc=r=8000:cl=stereo", "-t", "610", "-compression_level", "0", path)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("audio fixture: %s %v", out, err)
	}
	audio, err := os.ReadFile(path)
	check.NoErr(err)
	l.Podcasts.media.Transport = mock.Transport(func(r *http.Request) (*http.Response, error) {
		return mock.Response(200, string(audio)), nil
	})
	const opening = `{"text":"Welcome","language":"English","duration":600,"segments":[{"start":1.25,"end":3,"text":" Welcome"}],"usage":{"seconds":600,"cost":0.002}}`
	const tail = `{"text":"Goodbye","duration":12,"segments":[{"start":2.5,"end":12.05,"text":"Goodbye"}],"usage":{"seconds":12}}`
	const silent = `{"text":"","duration":12,"segments":[]}`
	replies := []struct {
		language, body string
		status         int
	}{
		{"", opening, 200}, {"en", `{"error":{"message":"terminal test failure"}}`, 400},
		{"en", `{"text":"Goodbye","duration":12}`, 200}, // No timestamps. Never cache this as silence.
		{"en", tail, 200}, {"", opening, 200}, {"en", silent, 200},
	}
	var uploads [][]byte
	transport := mock.Transport(func(r *http.Request) (*http.Response, error) {
		if r.Method != "POST" || r.URL.String() != "https://openrouter.ai/api/v1/audio/transcriptions" || len(uploads) >= len(replies) {
			return nil, fmt.Errorf("unexpected request %d: %s", len(uploads), r.URL)
		}
		reply := replies[len(uploads)]
		file, _, err := r.FormFile("file")
		if err != nil {
			return nil, err
		}
		defer r.MultipartForm.RemoveAll()
		defer file.Close()
		if r.FormValue("model") != openrouter.TranscriptionModel || r.FormValue("language") != reply.language || r.FormValue("response_format") != "verbose_json" || r.FormValue("timestamp_granularities[]") != "segment" {
			t.Errorf("transcription form: %v", r.MultipartForm.Value)
		}
		data, err := io.ReadAll(file)
		if err != nil || !bytes.HasPrefix(data, []byte("fLaC")) || len(data) >= 25_000_000 {
			return nil, fmt.Errorf("invalid FLAC upload: %v", err)
		}
		uploads = append(uploads, data)
		return mock.Response(reply.status, reply.body), nil
	})
	l.Podcasts.ai = openrouter.NewWithHTTPClient("test", "sponsor-model", &http.Client{Transport: transport})
	load := func(i int) (database.PodcastTranscriptContent, error) {
		key := podcastSHA256(fmt.Appendf(nil, "%s:%s:chunk-v1:%d", input.transcriptKey, podcastSHA256(audio), i))
		return l.DB.GetPodcastTranscriptContent(ctx, "episode", key)
	}
	run := func(wantCalls int, fail bool) database.PodcastTranscriptContent {
		t.Helper()
		var ready []int
		content, err := l.Podcasts.generatePodcastTranscriptChunks(ctx, l.DB, input, func(c podcastTranscriptChunk) error {
			cached, err := load(c.Index)
			var details podcastChunkInputs
			if err != nil || cached.Source != "generated_chunk" || cached.ContentHash != podcastSHA256(cached.CuesJSON) || json.Unmarshal(cached.InputJSON, &details) != nil || details.Language != "en" || details.AudioHash != podcastSHA256(audio) {
				return fmt.Errorf("chunk %d not durable at publication: %+v %v", c.Index, cached, err)
			}
			ready = append(ready, c.Index)
			return nil
		})
		check.Equal(len(uploads), wantCalls)
		if fail {
			var failure *podcastProcessingError
			check.True(errors.As(err, &failure) && failure.code == "transcription_failed")
			check.Equal(ready, []int{0})
			_, err = load(1)
			check.True(errors.Is(err, sql.ErrNoRows))
		} else {
			check.NoErr(err)
			check.Equal(ready, []int{0, 1})
			check.Equal(content.DurationMS, 610000)
		}
		return content
	}
	run(2, true)
	run(3, true)
	complete := run(4, false)
	var cues []transcriptCue
	check.NoErr(json.Unmarshal(complete.CuesJSON, &cues))
	check.Equal(cues, []transcriptCue{{0, 1250, 3000, "Welcome"}, {1, 600500, 610000, "Goodbye"}})
	check.Equal(run(4, false), complete) // Fully cached, including language, offsets and usage.
	audio = append(audio, 0)             // Same decoded samples, different enclosure bytes.
	changed := run(6, false)
	check.NoErr(json.Unmarshal(changed.CuesJSON, &cues))
	check.Equal(cues, []transcriptCue{{0, 1250, 3000, "Welcome"}})
	for i, want := range []int{0, 1, 1, 1, 0, 1} {
		if !bytes.Equal(uploads[i], uploads[want]) {
			t.Fatalf("wrong upload for request %d", i)
		}
	}
	// Probe the actual multipart uploads, not a second conversion of the source.
	for i, want := range []string{"16000,1,600.000000,16", "16000,1,12.000000,16"} {
		probe := exec.CommandContext(ctx, "ffprobe", "-v", "error", "-show_entries", "stream=sample_rate,channels,duration,bits_per_raw_sample", "-of", "csv=p=0", "pipe:0")
		probe.Stdin = bytes.NewReader(uploads[i])
		out, err := probe.Output()
		check.NoErr(err)
		check.Equal(string(bytes.TrimSpace(out)), want)
	}
}

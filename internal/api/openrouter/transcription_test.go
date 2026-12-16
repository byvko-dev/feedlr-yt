package openrouter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/cufee/feedlr-yt/tests/mock"
)

const validTranscription = `{"text":"Hello there.","duration":2.5,"segments":[{"start":0,"end":1.25,"text":"Hello there."}],"usage":{"seconds":2.5,"cost":0.0002,"provider_value":"preserved"}}`

func transcriptionFile(t *testing.T) (string, []byte) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "audio.flac")
	audio := []byte("fLaC\x00\x01test-audio")
	if err := os.WriteFile(path, audio, 0600); err != nil {
		t.Fatal(err)
	}
	return path, audio
}

func TestTranscribeMultipartAndFixedModel(t *testing.T) {
	path, audio := transcriptionFile(t)
	c := New("test-key", "configured/sponsor-model")
	c.http = &http.Client{Transport: mock.Transport(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodPost || r.URL.String() != "https://openrouter.ai/api/v1/audio/transcriptions" {
			t.Fatalf("wrong transcription endpoint: %s %s", r.Method, r.URL)
		}
		if r.Header.Get("Authorization") != "Bearer test-key" {
			t.Fatal("missing configured authorization")
		}
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Fatal(err)
		}
		defer r.MultipartForm.RemoveAll()
		file, header, err := r.FormFile("file")
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		data, err := io.ReadAll(file)
		if err != nil || !bytes.Equal(data, audio) || len(r.MultipartForm.File["file"]) != 1 || header.Header.Get("Content-Type") != "audio/flac" || header.Header.Get("Content-Disposition") != `form-data; name="file"; filename="audio.flac"` {
			t.Fatalf("wrong FLAC upload: %v, %v", header, err)
		}
		if len(r.MultipartForm.Value) != 3 || r.FormValue("model") != "openai/whisper-large-v3-turbo" || r.FormValue("response_format") != "verbose_json" || r.FormValue("timestamp_granularities[]") != "segment" {
			t.Fatalf("wrong transcription fields: %+v", r.MultipartForm.Value)
		}
		resp := mock.Response(http.StatusOK, validTranscription)
		resp.Header.Set("X-Generation-Id", "generation-test")
		return resp, nil
	})}
	result, err := c.Transcribe(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	if result.Text != "Hello there." || result.Duration != 2.5 || len(result.Segments) != 1 || result.Segments[0].Start != 0 || result.Segments[0].End != 1.25 || result.GenerationID != "generation-test" {
		t.Fatalf("unexpected result: %+v", result)
	}
	if string(result.Usage) != `{"seconds":2.5,"cost":0.0002,"provider_value":"preserved"}` {
		t.Fatalf("usage was changed: %s", result.Usage)
	}
}

func TestTranscribeWithLanguagePreservesProviderLanguage(t *testing.T) {
	path, _ := transcriptionFile(t)
	c := NewWithHTTPClient("key", "model", &http.Client{Transport: mock.Transport(func(r *http.Request) (*http.Response, error) {
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Fatal(err)
		}
		defer r.MultipartForm.RemoveAll()
		if r.FormValue("language") != "en" {
			t.Fatalf("wrong language: %v", r.MultipartForm.Value)
		}
		return mock.Response(200, `{"text":"","segments":[],"language":"English"}`), nil
	})})
	if result, err := c.TranscribeWithLanguage(t.Context(), path, " EN "); err != nil || result.Language != "English" {
		t.Fatalf("reported language changed: %q, %v", result.Language, err)
	}
}

func TestTranscribeWithLanguageRejectsInvalidCodes(t *testing.T) {
	c := New("test-key", "model")
	c.http = &http.Client{Transport: mock.Transport(func(*http.Request) (*http.Response, error) {
		t.Fatal("invalid language reached provider")
		return nil, errors.New("unexpected provider call")
	})}
	for _, language := range []string{"en-US", "e1", "é"} {
		if _, err := c.TranscribeWithLanguage(t.Context(), "nonexistent.flac", language); err == nil || !strings.Contains(err.Error(), "ISO 639-1") {
			t.Fatalf("expected language validation error for %q, got %v", language, err)
		}
	}
}

func TestTranscribeSilenceAndMalformedResponses(t *testing.T) {
	path, _ := transcriptionFile(t)
	for _, tc := range []struct {
		name string
		body string
		ok   bool
	}{
		{"silence", `{"text":"","duration":2,"segments":[]}`, true},
		{"provider silence interval", `{"text":"","language":"en","duration":6,"segments":[{"start":0,"end":6,"text":""}]}`, true},
		{"invalid provider silence interval", `{"text":"","segments":[{"start":0,"end":0,"text":""}]}`, false},
		{"whitespace silence", `{"text":" \n","segments":[]}`, true},
		{"optional duration", `{"text":"Hello","segments":[{"start":0,"end":1,"text":"Hello"}]}`, true},
		{"adjacent segments", `{"text":"Hello world","segments":[{"start":0,"end":1,"text":"Hello"},{"start":1,"end":2,"text":"world"}]}`, true},
		{"missing segments", `{"text":""}`, false},
		{"null segments", `{"text":"","segments":null}`, false},
		{"missing text", `{"segments":[]}`, false},
		{"null text", `{"text":null,"segments":[]}`, false},
		{"untimestamped text", `{"text":"Hello","segments":[]}`, false},
		{"null duration", `{"text":"","duration":null,"segments":[]}`, false},
		{"negative duration", `{"text":"","duration":-1,"segments":[]}`, false},
		{"nonfinite duration", `{"text":"","duration":1e999,"segments":[]}`, false},
		{"wrong duration type", `{"text":"","duration":"2","segments":[]}`, false},
		{"missing start", `{"text":"Hello","segments":[{"end":1,"text":"Hello"}]}`, false},
		{"missing end", `{"text":"Hello","segments":[{"start":0,"text":"Hello"}]}`, false},
		{"missing segment text", `{"text":"Hello","segments":[{"start":0,"end":1}]}`, false},
		{"negative timestamp", `{"text":"Hello","segments":[{"start":-1,"end":1,"text":"Hello"}]}`, false},
		{"empty timestamp interval", `{"text":"Hello","segments":[{"start":1,"end":1,"text":"Hello"}]}`, false},
		{"reversed timestamp interval", `{"text":"Hello","segments":[{"start":2,"end":1,"text":"Hello"}]}`, false},
		{"equal start timestamps", `{"text":"Hello world","segments":[{"start":0,"end":2,"text":"Hello"},{"start":0,"end":3,"text":"world"}]}`, true},
		{"unordered overlapping timestamps", `{"text":"Hello world","segments":[{"start":2,"end":3,"text":"Hello"},{"start":1,"end":4,"text":"world"}]}`, false},
		{"unordered timestamps", `{"text":"Hello world","segments":[{"start":2,"end":3,"text":"Hello"},{"start":0,"end":1,"text":"world"}]}`, false},
		{"nonfinite timestamp", `{"text":"Hello","segments":[{"start":0,"end":1e999,"text":"Hello"}]}`, false},
		{"empty segment text", `{"text":"Hello","segments":[{"start":0,"end":1,"text":""}]}`, false},
		{"segments without text", `{"text":"","segments":[{"start":0,"end":1,"text":"Hello"}]}`, false},
		{"invalid JSON", `{`, false},
		{"trailing JSON", `{"text":"","segments":[]} {}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			c := New("test-key", "configured/model")
			c.http = &http.Client{Transport: mock.Transport(func(*http.Request) (*http.Response, error) {
				calls++
				return mock.Response(http.StatusOK, tc.body), nil
			})}
			result, err := c.Transcribe(t.Context(), path)
			if (err == nil) != tc.ok {
				t.Fatalf("error=%v, expected valid=%t", err, tc.ok)
			}
			if calls != 1 {
				t.Fatalf("decoded responses should not retry, calls=%d", calls)
			}
			if tc.ok && (result.Segments == nil || (strings.TrimSpace(result.Text) == "") != (len(result.Segments) == 0)) {
				t.Fatalf("wrong silence normalization: %+v", result)
			}
		})
	}
}

func TestTranscribePreservesOverlappingSegments(t *testing.T) {
	path, _ := transcriptionFile(t)
	calls := 0
	c := New("test-key", "model")
	c.http = &http.Client{Transport: mock.Transport(func(*http.Request) (*http.Response, error) {
		calls++

		return mock.Response(http.StatusOK, `{"text":"Hello world","duration":602,"segments":[{"start":294.51,"end":295.01,"text":"Hello"},{"start":294.63,"end":303.15,"text":"world"}]}`), nil
	})}
	result, err := c.Transcribe(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	want := []TranscriptionSegment{
		{Start: 294.51, End: 295.01, Text: "Hello"},
		{Start: 294.63, End: 303.15, Text: "world"},
	}
	if calls != 1 || result.Text != "Hello world" || len(result.Segments) != len(want) {
		t.Fatalf("unexpected overlapping response: %+v, calls=%d", result, calls)
	}
	for i, segment := range result.Segments {
		if segment != want[i] {
			t.Fatalf("segment %d changed: got=%+v want=%+v", i, segment, want[i])
		}
	}
}

func TestTranscriptionTimestampDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		name, body, want string
	}{
		{
			"missing field",
			`{"text":"private transcript","segments":[{"end":1,"text":"private transcript"}]}`,
			"timestamp segment 0 omitted start, end, or text",
		},
		{
			"invalid interval",
			`{"text":"private transcript","segments":[{"start":2,"end":1,"text":"private transcript"}]}`,
			"invalid timestamp segment 0 (start=2 end=1)",
		},
		{
			"unordered starts",
			`{"text":"private transcript","segments":[{"start":2,"end":3,"text":"private transcript"},{"start":1,"end":4,"text":"private transcript"}]}`,
			"unordered timestamp segment 1 (start=1 end=4 previous_start=2)",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := decodeTranscription([]byte(tc.body))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("missing timestamp diagnostics: got=%v want=%q", err, tc.want)
			}
			if strings.Contains(err.Error(), "private transcript") {
				t.Fatal("timestamp diagnostics exposed transcript text")
			}
		})
	}
}

func TestTranscribeProviderErrorDiagnostics(t *testing.T) {
	path, _ := transcriptionFile(t)
	calls := 0
	c := New("fake-provider-secret", "model")
	c.http = &http.Client{Transport: mock.Transport(func(*http.Request) (*http.Response, error) {
		calls++
		return mock.Response(http.StatusBadRequest, `{"error":{"message":"Provider returned error: fake-provider-secret","metadata":{"provider_name":"Groq","raw":"{\"error\":{\"message\":\"Invalid language en\\n fake-provider-secret\",\"sensitive_extra\":\"must not expose\"}}"}}}`), nil
	})}
	_, err := c.TranscribeWithLanguage(t.Context(), path, "en")
	var providerError *TranscriptionProviderError
	if !errors.As(err, &providerError) || calls != 1 || providerError.StatusCode != 400 || providerError.ProviderName != "Groq" {
		t.Fatalf("provider error metadata missing: error=%v calls=%d", err, calls)
	}
	if providerError.Message != "Provider returned error: [redacted]" || providerError.Detail != "Invalid language en [redacted]" {
		t.Fatalf("unexpected bounded diagnostics: %+v", providerError)
	}
	if strings.Contains(err.Error(), "language") || strings.Contains(err.Error(), "secret") || strings.Contains(providerError.Detail, "must not expose") {
		t.Fatal("ordinary error or diagnostics exposed raw provider data")
	}
}

func TestTranscriptionProviderErrorBounds(t *testing.T) {
	body, err := json.Marshal(map[string]any{"error": map[string]any{"message": strings.Repeat("x", 900)}})
	if err != nil {
		t.Fatal(err)
	}
	providerError := decodeTranscriptionProviderError(400, body, "")
	if len([]rune(providerError.Message)) != 513 {
		t.Fatalf("provider message was not bounded: %d characters", len([]rune(providerError.Message)))
	}
	if malformed := decodeTranscriptionProviderError(400, []byte(`not JSON`), ""); malformed.Message != "" || malformed.StatusCode != 400 {
		t.Fatalf("malformed provider body was retained: %+v", malformed)
	}
}

func TestTranscribeMultipartCapIncludesEnvelope(t *testing.T) {
	for _, size := range []int64{maxMultipartBytes, maxMultipartBytes - 1} {
		t.Run(strconv.FormatInt(size, 10), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "large.flac")
			file, err := os.Create(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := file.Truncate(size); err != nil {
				file.Close()
				t.Fatal(err)
			}
			file.Close()
			c := New("test-key", "model")
			c.http = &http.Client{Transport: mock.Transport(func(*http.Request) (*http.Response, error) {
				t.Fatal("oversized multipart request reached provider")
				return nil, errors.New("unexpected provider call")
			})}
			if _, err := c.Transcribe(t.Context(), path); err == nil || !strings.Contains(err.Error(), "25 MB") {
				t.Fatalf("expected multipart cap error, got %v", err)
			}
		})
	}
}

func TestTranscribeResponseSizeLimit(t *testing.T) {
	path, _ := transcriptionFile(t)
	for _, size := range []int{2 << 20, (2 << 20) + 1} {
		body := validTranscription + strings.Repeat(" ", size-len(validTranscription))
		calls := 0
		c := New("test-key", "model")
		c.http = &http.Client{Transport: mock.Transport(func(*http.Request) (*http.Response, error) {
			calls++
			return mock.Response(http.StatusOK, body), nil
		})}
		_, err := c.Transcribe(t.Context(), path)
		if size == 2<<20 && err != nil {
			t.Fatalf("response at limit rejected: %v", err)
		}
		if size > 2<<20 && (err == nil || !strings.Contains(err.Error(), "size limit")) {
			t.Fatalf("expected response limit error, got %v", err)
		}
		if calls != 1 {
			t.Fatalf("oversized response retried: %d calls", calls)
		}
	}
}

type trackedBody struct {
	io.Reader
	closed bool
}

func (b *trackedBody) Close() error { b.closed = true; return nil }

func TestTranscribeStatusRetriesAndBodyReplay(t *testing.T) {
	path, _ := transcriptionFile(t)
	for _, tc := range []struct {
		status int
		calls  int
		ok     bool
	}{
		{http.StatusRequestTimeout, 3, true},
		{http.StatusTooManyRequests, 3, true},
		{http.StatusInternalServerError, 3, true},
		{http.StatusBadGateway, 3, true},
		{http.StatusUnauthorized, 1, false},
		{http.StatusForbidden, 1, false},
		{http.StatusBadRequest, 1, false},
		{http.StatusRequestEntityTooLarge, 1, false},
	} {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			calls := 0
			var firstBody []byte
			var responseBodies []*trackedBody
			c := New("test-key", "model")
			c.http = &http.Client{Transport: mock.Transport(func(r *http.Request) (*http.Response, error) {
				calls++
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Fatal(err)
				}
				if calls == 1 {
					firstBody = body
				} else if !bytes.Equal(firstBody, body) {
					t.Fatal("retried multipart body changed")
				}
				status, content := tc.status, "provider detail must not leak"
				if tc.ok && calls == 3 {
					status, content = http.StatusOK, validTranscription
				}
				responseBody := &trackedBody{Reader: strings.NewReader(content)}
				responseBodies = append(responseBodies, responseBody)
				return &http.Response{StatusCode: status, Header: http.Header{"Retry-After": {"0"}}, Body: responseBody}, nil
			})}
			_, err := c.Transcribe(t.Context(), path)
			if (err == nil) != tc.ok || calls != tc.calls {
				t.Fatalf("error=%v, calls=%d, expected success=%t calls=%d", err, calls, tc.ok, tc.calls)
			}
			if err != nil && strings.Contains(err.Error(), "must not leak") {
				t.Fatal("provider error body leaked")
			}
			for _, body := range responseBodies {
				if !body.closed {
					t.Fatal("response body was not closed")
				}
			}
		})
	}
}

func TestTranscribeNetworkRetriesAreBounded(t *testing.T) {
	path, _ := transcriptionFile(t)
	for _, tc := range []struct {
		name  string
		err   error
		calls int
	}{
		{"network timeout", os.ErrDeadlineExceeded, 3},
		{"connection EOF", io.EOF, 3},
		{"connection reset", syscall.ECONNRESET, 3},
		{"temporary DNS failure", &net.DNSError{Err: "temporary DNS failure", IsTemporary: true}, 3},
		{"terminal error", errors.New("invalid transport configuration"), 1},
		{"cancellation", context.Canceled, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				calls := 0
				c := NewWithHTTPClient("key", "model", &http.Client{Transport: mock.Transport(func(*http.Request) (*http.Response, error) {
					calls++
					return nil, tc.err
				})})
				start := time.Now()
				_, err := c.Transcribe(t.Context(), path)
				if !errors.Is(err, tc.err) || calls != tc.calls || (calls == 3 && time.Since(start) != 750*time.Millisecond) {
					t.Fatalf("got %v after %d calls in %v", err, calls, time.Since(start))
				}
			})
		})
	}
}

func TestTranscribeInterruptedResponseRetries(t *testing.T) {
	path, _ := transcriptionFile(t)
	calls := 0
	var interruptedBodies []*trackedBody
	c := New("test-key", "model")
	c.http = &http.Client{Transport: mock.Transport(func(*http.Request) (*http.Response, error) {
		calls++
		if calls == 3 {
			return mock.Response(http.StatusOK, validTranscription), nil
		}
		body := &trackedBody{Reader: io.MultiReader(strings.NewReader(`{"text":"`), iotest.ErrReader(io.ErrUnexpectedEOF))}
		interruptedBodies = append(interruptedBodies, body)
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Retry-After": {"0"}}, Body: body}, nil
	})}
	if _, err := c.Transcribe(t.Context(), path); err != nil || calls != 3 {
		t.Fatalf("interrupted response retry failed: error=%v calls=%d", err, calls)
	}
	for _, body := range interruptedBodies {
		if !body.closed {
			t.Fatal("interrupted response body was not closed")
		}
	}
}

func TestTranscribeExhaustedStatusRetries(t *testing.T) {
	path, _ := transcriptionFile(t)
	calls := 0
	c := New("test-key", "model")
	c.http = &http.Client{Transport: mock.Transport(func(*http.Request) (*http.Response, error) {
		calls++
		resp := mock.Response(http.StatusServiceUnavailable, "")
		resp.Header.Set("Retry-After", "0")
		return resp, nil
	})}
	if _, err := c.Transcribe(t.Context(), path); err == nil || calls != 3 {
		t.Fatalf("expected final status error after three attempts: error=%v calls=%d", err, calls)
	}
}

func TestProviderRetryAfterSecondsAndDate(t *testing.T) {
	now := time.Date(2026, 10, 10, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		value string
		want  time.Duration
	}{
		{"3", 3 * time.Second},
		{" 0 ", 0},
		{now.Add(5 * time.Second).Format(http.TimeFormat), 5 * time.Second},
		{now.Add(-time.Minute).Format(http.TimeFormat), 0},
		{"-1", 250 * time.Millisecond},
		{"malformed", 250 * time.Millisecond},
		{"9223372036854775807", time.Duration(1<<63 - 1)},
	} {
		if got := providerRetryDelay(tc.value, 250*time.Millisecond, now); got != tc.want {
			t.Fatalf("Retry-After %q: got %v, expected %v", tc.value, got, tc.want)
		}
	}
}

func TestTranscribeRetryAfterCancellation(t *testing.T) {
	path, _ := transcriptionFile(t)
	synctest.Test(t, func(t *testing.T) {
		for _, retryAfter := range []string{"60", time.Now().Add(time.Hour).UTC().Format(http.TimeFormat)} {
			ctx, cancel := context.WithCancel(t.Context())
			calls := 0
			body := &trackedBody{Reader: strings.NewReader("")}
			c := New("test-key", "model")
			c.http = &http.Client{Transport: mock.Transport(func(*http.Request) (*http.Response, error) {
				calls++
				time.AfterFunc(time.Second, cancel)
				return &http.Response{StatusCode: http.StatusTooManyRequests, Header: http.Header{"Retry-After": {retryAfter}}, Body: body}, nil
			})}
			started := time.Now()
			_, err := c.Transcribe(ctx, path)
			cancel()
			if !errors.Is(err, context.Canceled) || calls != 1 || !body.closed || time.Since(started) != time.Second {
				t.Fatalf("Retry-After cancellation failed: error=%v calls=%d closed=%t", err, calls, body.closed)
			}
		}
	})
}

package openrouter

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/cufee/feedlr-yt/tests/mock"
)

func TestModelEnvironmentOverride(t *testing.T) {
	t.Setenv("PODCAST_SEGMENTS_OPENROUTER_API_KEY", "test-key")
	t.Setenv("PODCAST_SEGMENTS_ENABLED", "true")
	t.Setenv("PODCAST_SEGMENTS_MODEL", " custom/model ")
	if got := NewFromEnvironment(nil).Model(); got != "custom/model" {
		t.Fatalf("environment model ignored: %q", got)
	}
	t.Setenv("PODCAST_SEGMENTS_MODEL", "")
	if got := NewFromEnvironment(nil).Model(); got != DefaultModel {
		t.Fatalf("unexpected fallback: %q", got)
	}
	t.Setenv("PODCAST_SEGMENTS_ENABLED", "false")
	if NewFromEnvironment(nil) != nil {
		t.Fatal("disabled client should be nil")
	}
}

func TestCompletionReplaysOptionsAndReportsUsage(t *testing.T) {
	var first []byte
	calls := 0
	c := NewWithHTTPClient("key", "configured/model", &http.Client{Transport: mock.Transport(func(r *http.Request) (*http.Response, error) {
		calls++
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		if calls == 1 {
			first = body
			resp := mock.Response(429, "")
			resp.Header.Set("Retry-After", "0")
			return resp, nil
		}
		var request struct {
			Model     string
			MaxTokens int `json:"max_tokens"`
			Reasoning struct {
				Effort  string
				Exclude bool
			}
		}
		if !bytes.Equal(first, body) || json.Unmarshal(body, &request) != nil || request.Model != "configured/model" || request.MaxTokens != 16384 || request.Reasoning.Effort != "high" || !request.Reasoning.Exclude {
			t.Fatalf("unexpected replay: %s", body)
		}
		return mock.Response(200, `{"model":"actual/model","choices":[{"finish_reason":"stop","message":{"content":"{}"}}],"usage":{"prompt_tokens":20,"completion_tokens":3,"cost":0.012}}`), nil
	})})
	got, err := c.CompleteWithOptions(t.Context(), "system", "input", CompletionOptions{MaxTokens: 16384, ReasoningEffort: "high"})
	if err != nil || calls != 2 || got.Content != "{}" || got.Usage != (Usage{Model: "actual/model", InputTokens: 20, OutputTokens: 3, Cost: 0.012}) {
		t.Fatalf("completion: %+v, %v, calls=%d", got, err, calls)
	}
}

func TestCompletionRejectsUnusableResponsesWithoutRetry(t *testing.T) {
	for name, resp := range map[string]*http.Response{
		"unauthorized":     mock.Response(401, "private provider detail"),
		"broken JSON":      mock.Response(200, `{"choices":[`),
		"no choices":       mock.Response(200, `{"choices":[]}`),
		"empty content":    mock.Response(200, `{"choices":[{"finish_reason":"stop","message":{"content":" "}}]}`),
		"no finish reason": mock.Response(200, `{"choices":[{"message":{"content":"{}"}}]}`),
		"filtered":         mock.Response(200, `{"choices":[{"finish_reason":"content_filter","message":{"content":"{}"}}]}`),
		"token limit":      mock.Response(200, `{"choices":[{"finish_reason":"length","message":{"content":"{}"}}]}`),
	} {
		t.Run(name, func(t *testing.T) {
			calls := 0
			c := NewWithHTTPClient("key", "model", &http.Client{Transport: mock.Transport(func(*http.Request) (*http.Response, error) {
				calls++
				return resp, nil
			})})
			got, err := c.Complete(t.Context(), "system", "input")
			if err == nil || got != (Result{}) || calls != 1 || strings.Contains(err.Error(), "private provider detail") {
				t.Fatalf("completion: %+v, %v, calls=%d", got, err, calls)
			}
		})
	}
}

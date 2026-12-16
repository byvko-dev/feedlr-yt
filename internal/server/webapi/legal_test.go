package webapi

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/cufee/feedlr-yt/internal/logic"
)

type testTransport func(*http.Request) (*http.Response, error)

func (f testTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestLegalDocumentUsesAllowlistBoundsAndSanitizedContent(t *testing.T) {
	api := New(&logic.Library{}, nil, nil, nil, nil)
	f := &fixture{app: apiApp(t, api)}
	var requested string
	response := `<h1>Privacy</h1><p>Actual legal text</p><script>alert(1)</script><a href="javascript:alert(1)">bad</a>`
	api.documents = api.documents.Transport(testTransport(func(r *http.Request) (*http.Response, error) {
		requested = r.URL.String()
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(response))}, nil
	}))
	res, v := f.request(t, "GET", "/legal/privacy-policy", "", "", "")
	if res.StatusCode != 200 {
		t.Fatalf("legal: %d %#v", res.StatusCode, v)
	}
	f.check(t, v, "LegalDocument")
	html := v.(map[string]any)["html"].(string)
	if requested != "https://byvko-dev.github.io/legal/privacy-policy" || !strings.Contains(html, "Actual legal text") || strings.Contains(html, "<script") || strings.Contains(html, "javascript:") {
		t.Fatalf("unsafe or replaced legal document: %s (%s)", html, requested)
	}
	requested = ""
	res, v = f.request(t, "GET", "/legal/arbitrary", "", "", "")
	if res.StatusCode != 404 || requested != "" {
		t.Fatalf("unlisted document fetched %q: %d %#v", requested, res.StatusCode, v)
	}
	for _, tc := range []struct {
		name           string
		status         int
		body, redirect string
	}{
		{"offline", 0, "", ""},
		{"upstream unavailable", 503, "", ""},
		{"oversized", 200, strings.Repeat("x", (1<<20)+1), ""},
		{"foreign redirect", 302, "", "https://example.test/legal"},
		{"insecure redirect", 302, "", "http://byvko-dev.github.io/legal"},
	} {
		requested = ""
		api.documents = api.documents.Transport(testTransport(func(r *http.Request) (*http.Response, error) {
			requested = r.URL.String()
			if tc.status == 0 || requested != "https://byvko-dev.github.io/legal/terms-of-service-partial" {
				return nil, errors.New("offline")
			}
			return &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(tc.body)), Header: http.Header{"Location": {tc.redirect}}}, nil
		}))
		res, v = f.request(t, "GET", "/legal/terms-of-service", "", "", "")
		if requested != "https://byvko-dev.github.io/legal/terms-of-service-partial" || res.StatusCode != 502 || v.(map[string]any)["error"].(map[string]any)["code"] != "legal_unavailable" {
			t.Errorf("%s: fetched %q: %d %#v", tc.name, requested, res.StatusCode, v)
		}
	}
}

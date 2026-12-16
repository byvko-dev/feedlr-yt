package metrics

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
)

func scrape(t *testing.T, r *Recorder) string {
	t.Helper()
	w := httptest.NewRecorder()
	r.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("metrics returned %d: %s", w.Code, w.Body.String())
	}
	return w.Body.String()
}

func TestRecorderIsolation(t *testing.T) {
	first, second := New(), New()
	first.IncHTTPRequest("GET", "/feed", 200)
	first.ObservePlaybackStartup(2)
	if body := scrape(t, first); !strings.Contains(body, "feedlr_http_requests_total{") || !strings.Contains(body, "feedlr_playback_startup_seconds_count 1\n") {
		t.Fatal("first recorder did not expose its observations")
	}
	body := scrape(t, second)
	if strings.Contains(body, "feedlr_http_requests_total") || !strings.Contains(body, "feedlr_playback_startup_seconds_count 0\n") {
		t.Error("second recorder inherited observations from the first")
	}
	for _, name := range []string{"go_goroutines", "process_cpu_seconds_total"} {
		if !strings.Contains(body, "\n"+name+" ") {
			t.Errorf("missing standard metric %s", name)
		}
	}

	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, family := range families {
		if strings.HasPrefix(family.GetName(), "feedlr_") {
			t.Errorf("default registry contains %s", family.GetName())
		}
	}
}

func TestRecorderLabels(t *testing.T) {
	failed := errors.New("failed")
	record := func(r *Recorder) {
		r.IncHTTPRequest("GET", " /Feed/{id} ", 204)
		r.IncHTTPRequest("", "/*", 0)
		r.IncUserEvent(" Login ", "Success")
		r.IncUserAction("Save", "")
		r.ObserveYouTubeAPICall("Web", "List", failed)
		r.ObservePodcastAPICall("RSS", "Fetch", nil)
		r.ObserveYouTubeOAuthCall("Token", nil)
		r.ObserveYouTubeTVCall("Pair", failed)
		r.ObserveVideoRefresh("Fetch", nil)
		r.AddVideoRefreshItems("Fetch", 4)
		r.ObserveBackgroundTask("Sync", failed)
		r.ObserveTVSyncEvent("Start", nil)
		r.ObserveProxyEvent("TV", "Route", nil)
		r.ObserveProxyError("TV", "Dial", "Timeout")
		r.ObservePodcastSegmentAnalysis("Success", 2, []string{"Ad", " ad "})
		r.ObservePlayback("Start", "OK")
		r.ObservePlaybackStartup(1.5)
		r.ObservePodcastProcessingStage("Scan", "OK", 10)
		r.ObservePodcastProviderCost("Scan", 0.25)
	}
	r := New()
	record(r)
	record(nil) // All recording methods must be safe with metrics disabled.
	lines := strings.Split(scrape(t, r), "\n")
	for _, want := range []string{
		`feedlr_http_requests_total{method="get",route="/Feed/{id}",status_class="2xx"} 1`,
		`feedlr_http_requests_total{method="unknown",route="unknown",status_class="unknown"} 1`,
		`feedlr_users_events_total{event="login",outcome="success"} 1`,
		`feedlr_user_actions_total{action="save",outcome="unknown"} 1`,
		`feedlr_youtube_api_calls_total{client="web",operation="list",outcome="error"} 1`,
		`feedlr_podcast_api_calls_total{client="rss",operation="fetch",outcome="success"} 1`,
		`feedlr_youtube_oauth_calls_total{operation="token",outcome="success"} 1`,
		`feedlr_youtube_tv_calls_total{operation="pair",outcome="error"} 1`,
		`feedlr_video_refresh_operations_total{operation="fetch",outcome="success"} 1`,
		`feedlr_video_refresh_items_total{operation="fetch"} 4`,
		`feedlr_background_tasks_total{outcome="error",task="sync"} 1`,
		`feedlr_youtube_tv_sync_events_total{event="start",outcome="success"} 1`,
		`feedlr_proxy_events_total{event="route",outcome="success",scope="tv"} 1`,
		`feedlr_proxy_errors_total{kind="timeout",scope="tv",stage="dial"} 1`,
		`feedlr_podcast_segment_analysis_total{outcome="success"} 1`,
		`feedlr_podcast_segment_analysis_duration_seconds_sum 2`,
		`feedlr_podcast_segment_analysis_segments_total{category="ad"} 2`,
		`feedlr_playback_events_total{event="Start",reason="OK"} 1`,
		`feedlr_playback_startup_seconds_sum 1.5`,
		`feedlr_podcast_processing_stage_duration_seconds_sum{outcome="OK",stage="Scan"} 10`,
		`feedlr_podcast_processing_provider_cost_usd_total{operation="Scan"} 0.25`,
	} {
		if !slices.Contains(lines, want) {
			t.Errorf("missing sample: %s", want)
		}
	}
}

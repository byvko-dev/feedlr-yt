package metrics

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Recorder owns an isolated Prometheus registry. Recording on a nil Recorder is a no-op.
type Recorder struct {
	registry *prometheus.Registry

	httpRequestsTotal              *prometheus.CounterVec
	usersTotal                     *prometheus.CounterVec
	userActionsTotal               *prometheus.CounterVec
	youtubeAPICallsTotal           *prometheus.CounterVec
	youtubeOAuthCallsTotal         *prometheus.CounterVec
	youtubeTVCallsTotal            *prometheus.CounterVec
	podcastAPICallsTotal           *prometheus.CounterVec
	videoRefreshTotal              *prometheus.CounterVec
	videoRefreshItemsTotal         *prometheus.CounterVec
	backgroundTasksTotal           *prometheus.CounterVec
	tvSyncEventsTotal              *prometheus.CounterVec
	proxyEventsTotal               *prometheus.CounterVec
	proxyErrorsTotal               *prometheus.CounterVec
	podcastSegmentAnalysesTotal    *prometheus.CounterVec
	podcastSegmentAnalysisDuration prometheus.Histogram
	podcastSegmentSegmentsTotal    *prometheus.CounterVec
	playbackEvents                 *prometheus.CounterVec
	playbackStartup                prometheus.Histogram
	podcastProcessingStageDuration *prometheus.HistogramVec
	podcastProviderCost            *prometheus.CounterVec
}

func New() *Recorder {
	r := &Recorder{registry: prometheus.NewRegistry()}
	r.registry.MustRegister(
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		collectors.NewGoCollector(),
	)

	const namespace = "feedlr"
	factory := promauto.With(r.registry)
	counterVec := func(subsystem, name, help string, labels ...string) *prometheus.CounterVec {
		return factory.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Subsystem: subsystem,
			Name:      name,
			Help:      help,
		}, labels)
	}

	r.httpRequestsTotal = counterVec("http", "requests_total",
		"Total number of HTTP requests served by route.", "method", "route", "status_class")
	r.usersTotal = counterVec("users", "events_total",
		"Total number of user lifecycle/auth events.", "event", "outcome")
	r.userActionsTotal = counterVec("user_actions", "total",
		"Total number of user-triggered actions.", "action", "outcome")

	r.youtubeAPICallsTotal = counterVec("youtube_api", "calls_total",
		"Total number of YouTube API calls.", "client", "operation", "outcome")
	r.youtubeOAuthCallsTotal = counterVec("youtube_oauth", "calls_total",
		"Total number of YouTube OAuth client calls.", "operation", "outcome")
	r.youtubeTVCallsTotal = counterVec("youtube_tv", "calls_total",
		"Total number of YouTube TV lounge client calls.", "operation", "outcome")
	r.podcastAPICallsTotal = counterVec("podcast_api", "calls_total",
		"Total number of podcast API calls.", "client", "operation", "outcome")

	r.videoRefreshTotal = counterVec("video_refresh", "operations_total",
		"Total number of video refresh/cache operations.", "operation", "outcome")
	r.videoRefreshItemsTotal = counterVec("video_refresh", "items_total",
		"Total number of videos processed by refresh/cache operations.", "operation")
	r.backgroundTasksTotal = counterVec("background_tasks", "total",
		"Total number of background task executions.", "task", "outcome")
	r.tvSyncEventsTotal = counterVec("youtube_tv_sync", "events_total",
		"Total number of YouTube TV sync events.", "event", "outcome")

	r.proxyEventsTotal = counterVec("proxy", "events_total",
		"Total number of proxy configuration and routing events.", "scope", "event", "outcome")
	r.proxyErrorsTotal = counterVec("proxy", "errors_total",
		"Total number of proxy-related request errors.", "scope", "stage", "kind")

	r.podcastSegmentAnalysesTotal = counterVec("podcast_segment_analysis", "total",
		"Total transcript segment analyses.", "outcome")
	r.podcastSegmentAnalysisDuration = factory.NewHistogram(prometheus.HistogramOpts{
		Namespace: namespace, Subsystem: "podcast_segment_analysis", Name: "duration_seconds",
		Help: "Transcript segment analysis duration.",
	})
	r.podcastSegmentSegmentsTotal = counterVec("podcast_segment_analysis", "segments_total",
		"Persisted transcript segments.", "category")

	r.playbackEvents = counterVec("playback", "events_total",
		"Playback resolution, health, media and browser outcomes by reason.", "event", "reason")
	r.playbackStartup = factory.NewHistogram(prometheus.HistogramOpts{
		Namespace: namespace, Subsystem: "playback", Name: "startup_seconds",
		Help:    "Browser native playback time to first frame.",
		Buckets: []float64{0.5, 1, 2, 4, 8, 10, 15, 30},
	})

	r.podcastProcessingStageDuration = factory.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: namespace, Subsystem: "podcast_processing", Name: "stage_duration_seconds",
		Help:    "Podcast preparation and scanning stage duration.",
		Buckets: []float64{1, 5, 10, 20, 30, 60, 120, 300, 600, 1800},
	}, []string{"stage", "outcome"})
	r.podcastProviderCost = counterVec("podcast_processing", "provider_cost_usd_total",
		"Provider reported cost of successful podcast requests in USD; reconcile retries with provider billing.",
		"operation")
	return r
}

func (r *Recorder) Handler() http.Handler {
	if r == nil {
		return http.NotFoundHandler()
	}
	return promhttp.HandlerFor(r.registry, promhttp.HandlerOpts{})
}

func (r *Recorder) ObservePodcastSegmentAnalysis(outcome string, duration float64, categories []string) {
	if r == nil {
		return
	}
	r.podcastSegmentAnalysesTotal.WithLabelValues(normalizeLabel(outcome)).Inc()
	r.podcastSegmentAnalysisDuration.Observe(duration)
	for _, category := range categories {
		r.podcastSegmentSegmentsTotal.WithLabelValues(normalizeLabel(category)).Inc()
	}
}

func (r *Recorder) IncHTTPRequest(method, route string, statusCode int) {
	if r == nil {
		return
	}
	r.httpRequestsTotal.WithLabelValues(
		normalizeLabel(strings.ToUpper(method)),
		normalizeRoute(route),
		statusClass(statusCode),
	).Inc()
}

func (r *Recorder) IncUserEvent(event, outcome string) {
	if r == nil {
		return
	}
	r.usersTotal.WithLabelValues(normalizeLabel(event), normalizeLabel(outcome)).Inc()
}

func (r *Recorder) IncUserAction(action, outcome string) {
	if r == nil {
		return
	}
	r.userActionsTotal.WithLabelValues(normalizeLabel(action), normalizeLabel(outcome)).Inc()
}

func (r *Recorder) ObserveYouTubeAPICall(client, operation string, err error) {
	if r == nil {
		return
	}
	r.youtubeAPICallsTotal.WithLabelValues(
		normalizeLabel(client),
		normalizeLabel(operation),
		outcomeFromErr(err),
	).Inc()
}

func (r *Recorder) ObservePodcastAPICall(client, operation string, err error) {
	if r == nil {
		return
	}
	r.podcastAPICallsTotal.WithLabelValues(
		normalizeLabel(client),
		normalizeLabel(operation),
		outcomeFromErr(err),
	).Inc()
}

func (r *Recorder) ObserveYouTubeOAuthCall(operation string, err error) {
	if r == nil {
		return
	}
	r.youtubeOAuthCallsTotal.WithLabelValues(
		normalizeLabel(operation),
		outcomeFromErr(err),
	).Inc()
}

func (r *Recorder) ObserveYouTubeTVCall(operation string, err error) {
	if r == nil {
		return
	}
	r.youtubeTVCallsTotal.WithLabelValues(
		normalizeLabel(operation),
		outcomeFromErr(err),
	).Inc()
}

func (r *Recorder) ObserveVideoRefresh(operation string, err error) {
	if r == nil {
		return
	}
	r.videoRefreshTotal.WithLabelValues(
		normalizeLabel(operation),
		outcomeFromErr(err),
	).Inc()
}

func (r *Recorder) AddVideoRefreshItems(operation string, count int) {
	if r == nil || count <= 0 {
		return
	}
	r.videoRefreshItemsTotal.WithLabelValues(normalizeLabel(operation)).Add(float64(count))
}

func (r *Recorder) ObserveBackgroundTask(task string, err error) {
	if r == nil {
		return
	}
	r.backgroundTasksTotal.WithLabelValues(
		normalizeLabel(task),
		outcomeFromErr(err),
	).Inc()
}

func (r *Recorder) ObserveTVSyncEvent(event string, err error) {
	if r == nil {
		return
	}
	r.tvSyncEventsTotal.WithLabelValues(
		normalizeLabel(event),
		outcomeFromErr(err),
	).Inc()
}

func (r *Recorder) ObserveProxyEvent(scope, event string, err error) {
	if r == nil {
		return
	}
	r.proxyEventsTotal.WithLabelValues(
		normalizeLabel(scope),
		normalizeLabel(event),
		outcomeFromErr(err),
	).Inc()
}

func (r *Recorder) ObserveProxyError(scope, stage, kind string) {
	if r == nil {
		return
	}
	r.proxyErrorsTotal.WithLabelValues(
		normalizeLabel(scope),
		normalizeLabel(stage),
		normalizeLabel(kind),
	).Inc()
}

func statusClass(statusCode int) string {
	if statusCode <= 0 {
		return "unknown"
	}
	return strconv.Itoa(statusCode/100) + "xx"
}

func outcomeFromErr(err error) string {
	if err != nil {
		return "error"
	}
	return "success"
}

func normalizeRoute(route string) string {
	route = strings.TrimSpace(route)
	if route == "" || route == "/*" {
		return "unknown"
	}
	return route
}

func normalizeLabel(label string) string {
	label = strings.TrimSpace(strings.ToLower(label))
	if label == "" {
		return "unknown"
	}
	return label
}

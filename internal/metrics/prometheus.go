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
	factory := promauto.With(r.registry)
	r.httpRequestsTotal = factory.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "feedlr",
			Subsystem: "http",
			Name:      "requests_total",
			Help:      "Total number of HTTP requests served by route.",
		},
		[]string{"method", "route", "status_class"},
	)

	r.usersTotal = factory.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "feedlr",
			Subsystem: "users",
			Name:      "events_total",
			Help:      "Total number of user lifecycle/auth events.",
		},
		[]string{"event", "outcome"},
	)

	r.userActionsTotal = factory.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "feedlr",
			Subsystem: "user_actions",
			Name:      "total",
			Help:      "Total number of user-triggered actions.",
		},
		[]string{"action", "outcome"},
	)

	r.youtubeAPICallsTotal = factory.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "feedlr",
			Subsystem: "youtube_api",
			Name:      "calls_total",
			Help:      "Total number of YouTube API calls.",
		},
		[]string{"client", "operation", "outcome"},
	)

	r.youtubeOAuthCallsTotal = factory.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "feedlr",
			Subsystem: "youtube_oauth",
			Name:      "calls_total",
			Help:      "Total number of YouTube OAuth client calls.",
		},
		[]string{"operation", "outcome"},
	)

	r.youtubeTVCallsTotal = factory.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "feedlr",
			Subsystem: "youtube_tv",
			Name:      "calls_total",
			Help:      "Total number of YouTube TV lounge client calls.",
		},
		[]string{"operation", "outcome"},
	)

	r.podcastAPICallsTotal = factory.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "feedlr",
			Subsystem: "podcast_api",
			Name:      "calls_total",
			Help:      "Total number of podcast API calls.",
		},
		[]string{"client", "operation", "outcome"},
	)
	r.videoRefreshTotal = factory.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "feedlr",
			Subsystem: "video_refresh",
			Name:      "operations_total",
			Help:      "Total number of video refresh/cache operations.",
		},
		[]string{"operation", "outcome"},
	)

	r.videoRefreshItemsTotal = factory.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "feedlr",
			Subsystem: "video_refresh",
			Name:      "items_total",
			Help:      "Total number of videos processed by refresh/cache operations.",
		},
		[]string{"operation"},
	)

	r.backgroundTasksTotal = factory.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "feedlr",
			Subsystem: "background_tasks",
			Name:      "total",
			Help:      "Total number of background task executions.",
		},
		[]string{"task", "outcome"},
	)

	r.tvSyncEventsTotal = factory.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "feedlr",
			Subsystem: "youtube_tv_sync",
			Name:      "events_total",
			Help:      "Total number of YouTube TV sync events.",
		},
		[]string{"event", "outcome"},
	)

	r.proxyEventsTotal = factory.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "feedlr",
			Subsystem: "proxy",
			Name:      "events_total",
			Help:      "Total number of proxy configuration and routing events.",
		},
		[]string{"scope", "event", "outcome"},
	)

	r.proxyErrorsTotal = factory.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "feedlr",
			Subsystem: "proxy",
			Name:      "errors_total",
			Help:      "Total number of proxy-related request errors.",
		},
		[]string{"scope", "stage", "kind"},
	)
	r.podcastSegmentAnalysesTotal = factory.NewCounterVec(prometheus.CounterOpts{
		Namespace: "feedlr", Subsystem: "podcast_segment_analysis", Name: "total",
		Help: "Total transcript segment analyses.",
	}, []string{"outcome"})
	r.podcastSegmentAnalysisDuration = factory.NewHistogram(prometheus.HistogramOpts{
		Namespace: "feedlr", Subsystem: "podcast_segment_analysis", Name: "duration_seconds",
		Help: "Transcript segment analysis duration.",
	})
	r.podcastSegmentSegmentsTotal = factory.NewCounterVec(prometheus.CounterOpts{
		Namespace: "feedlr", Subsystem: "podcast_segment_analysis", Name: "segments_total",
		Help: "Persisted transcript segments.",
	}, []string{"category"})

	r.playbackEvents = factory.NewCounterVec(prometheus.CounterOpts{
		Namespace: "feedlr", Subsystem: "playback", Name: "events_total",
		Help: "Playback resolution, health, media and browser outcomes by reason.",
	}, []string{"event", "reason"})
	r.playbackStartup = factory.NewHistogram(prometheus.HistogramOpts{
		Namespace: "feedlr", Subsystem: "playback", Name: "startup_seconds",
		Help:    "Browser native playback time to first frame.",
		Buckets: []float64{0.5, 1, 2, 4, 8, 10, 15, 30},
	})

	r.podcastProcessingStageDuration = factory.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: "feedlr", Subsystem: "podcast_processing", Name: "stage_duration_seconds",
		Help:    "Podcast preparation and scanning stage duration.",
		Buckets: []float64{1, 5, 10, 20, 30, 60, 120, 300, 600, 1800},
	}, []string{"stage", "outcome"})
	r.podcastProviderCost = factory.NewCounterVec(prometheus.CounterOpts{
		Namespace: "feedlr", Subsystem: "podcast_processing", Name: "provider_cost_usd_total",
		Help: "Provider reported cost of successful podcast requests in USD; reconcile retries with provider billing.",
	}, []string{"operation"})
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

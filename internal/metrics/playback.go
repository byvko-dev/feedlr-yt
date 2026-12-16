package metrics

// ObservePlayback accepts server-controlled labels only. Browser events must
// pass the route's finite allowlist before reaching this method.
func (r *Recorder) ObservePlayback(event, reason string) {
	if r == nil {
		return
	}
	r.playbackEvents.WithLabelValues(event, reason).Inc()
}

func (r *Recorder) ObservePlaybackStartup(seconds float64) {
	if r == nil {
		return
	}
	r.playbackStartup.Observe(seconds)
}

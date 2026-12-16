package metrics

func (r *Recorder) ObservePodcastProcessingStage(stage, outcome string, seconds float64) {
	if r == nil {
		return
	}
	r.podcastProcessingStageDuration.WithLabelValues(stage, outcome).Observe(seconds)
}

func (r *Recorder) ObservePodcastProviderCost(operation string, cost float64) {
	if r != nil && cost > 0 {
		r.podcastProviderCost.WithLabelValues(operation).Add(cost)
	}
}

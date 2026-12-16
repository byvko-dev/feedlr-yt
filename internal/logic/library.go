package logic

import (
	"github.com/cufee/feedlr-yt/internal/api/sponsorblock"
	"github.com/cufee/feedlr-yt/internal/api/youtube"
	"github.com/cufee/feedlr-yt/internal/database"
	"github.com/cufee/feedlr-yt/internal/metrics"
)

type Library struct {
	Metrics  *metrics.Recorder
	DB       database.Client
	YouTube  *youtube.Client
	Sponsor  *sponsorblock.Client
	Podcasts *Podcasts
}

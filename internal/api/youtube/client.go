package youtube

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/cufee/feedlr-yt/internal/api/youtube/core"
	"github.com/cufee/feedlr-yt/internal/metrics"
	googletransport "google.golang.org/api/googleapi/transport"
	"google.golang.org/api/option"
	"google.golang.org/api/youtube/v3"
)

type Metadata interface {
	Video(context.Context, string) (core.Video, error)
	Channel(context.Context, string) (core.Channel, error)
}

type Client struct {
	service           *youtube.Service
	metadata          Metadata
	http              *http.Client
	recorder          *metrics.Recorder
	playerGate        chan struct{}
	nextPlayerRequest time.Time
}

// Only Data API v3 requests receive the API key. Metadata is anonymous.
func NewClientWithHTTPClient(apiKey string, metadata Metadata, httpClient *http.Client, recorder *metrics.Recorder) (*Client, error) {
	apiKey = strings.TrimSpace(apiKey)
	if apiKey == "" {
		return nil, errors.New("youtube api key empty")
	}
	if metadata == nil {
		return nil, errors.New("youtube metadata client is required")
	}
	if httpClient == nil {
		return nil, errors.New("youtube HTTP client is required")
	}

	serviceHTTPClient := *httpClient
	serviceHTTPClient.Transport = &googletransport.APIKey{
		Transport: serviceHTTPClient.Transport,
		Key:       apiKey,
	}

	service, err := youtube.NewService(
		context.Background(),
		option.WithHTTPClient(&serviceHTTPClient),
	)
	recorder.ObserveYouTubeAPICall("data_v3", "new_service", err)
	if err != nil {
		return nil, err
	}
	return &Client{
		service:    service,
		metadata:   metadata,
		http:       httpClient,
		recorder:   recorder,
		playerGate: make(chan struct{}, 1),
	}, nil
}

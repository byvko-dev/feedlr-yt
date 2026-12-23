package youtube

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/cufee/feedlr-yt/internal/api/youtube/core"
	"github.com/cufee/feedlr-yt/internal/metrics"
	"github.com/sethvargo/go-retry"
	googletransport "google.golang.org/api/googleapi/transport"
	"google.golang.org/api/option"
	"google.golang.org/api/youtube/v3"
)

type Metadata interface {
	Video(context.Context, string, ...string) (core.Video, error)
	Channel(context.Context, string) (core.Channel, error)
}

func retryMetadata[T any](ctx context.Context, retries uint64, fetch func(context.Context) (T, error)) (T, error) {
	attempt := 0
	b := retry.WithMaxRetries(retries, retry.NewConstant(500*time.Millisecond))
	return retry.DoValue(ctx, b, func(ctx context.Context) (T, error) {
		attempt++
		metadata, err := fetch(ctx)
		if ctx.Err() != nil {
			return metadata, ctx.Err()
		}
		var failure *core.Error
		if errors.As(err, &failure) && failure.Retryable(attempt) {
			return metadata, retry.RetryableError(err)
		}
		return metadata, err
	})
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

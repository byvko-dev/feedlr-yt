package youtube

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/cufee/feedlr-yt/internal/api/youtube/auth"
	"github.com/cufee/feedlr-yt/internal/metrics"
	googletransport "google.golang.org/api/googleapi/transport"
	"google.golang.org/api/option"
	"google.golang.org/api/youtube/v3"
)

type Client struct {
	service           *youtube.Service
	auth              *auth.Client
	http              *http.Client
	recorder          *metrics.Recorder
	playerGate        chan struct{}
	nextPlayerRequest time.Time
}

// NewClientWithHTTPClient lets bootstrap share a proxy transport with device
// authentication. Only Data API v3 requests receive the API key.
func NewClientWithHTTPClient(apiKey string, auth *auth.Client, httpClient *http.Client, recorder *metrics.Recorder) (*Client, error) {
	apiKey = strings.TrimSpace(apiKey)
	if apiKey == "" {
		return nil, errors.New("youtube api key empty")
	}
	if auth == nil {
		return nil, errors.New("auth client is required")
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
		auth:       auth,
		http:       httpClient,
		recorder:   recorder,
		playerGate: make(chan struct{}, 1),
	}, nil
}

func (c *Client) httpClientWithTimeout(timeout time.Duration) *http.Client {
	client := *c.http
	if client.Timeout == 0 || timeout < client.Timeout {
		client.Timeout = timeout
	}
	return &client
}

// publicPage fetches HTML without account credentials or Data API quota.
func (c *Client) publicPage(ctx context.Context, page, endpoint string, timeout time.Duration) (io.Reader, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	res, err := c.httpClientWithTimeout(timeout).Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s page returned HTTP %d", page, res.StatusCode)
	}
	const maxPageBytes = 8 << 20
	body, err := io.ReadAll(io.LimitReader(res.Body, maxPageBytes+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxPageBytes {
		return nil, fmt.Errorf("%s page exceeds size limit", page)
	}
	return bytes.NewReader(body), nil
}

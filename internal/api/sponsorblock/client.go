package sponsorblock

import (
	"errors"
	"net/http"
	"strings"
	"time"
)

type Client struct {
	apiURL string
	http   *http.Client
}

var ErrRequestTimeout = errors.New("request timeout")

// NewClient returns nil when SponsorBlock is disabled.
func NewClient(url string, transport http.RoundTripper) *Client {
	url = strings.TrimSpace(url)
	if url == "" {
		return nil
	}

	return &Client{
		http:   &http.Client{Transport: transport, Timeout: 500 * time.Millisecond},
		apiURL: url,
	}
}

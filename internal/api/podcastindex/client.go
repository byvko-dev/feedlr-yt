// Package podcastindex is a minimal client for the PodcastIndex.org API.
// It is only used for podcast discovery; episode data always comes from the
// podcasts' own RSS feeds.
package podcastindex

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/cufee/feedlr-yt/internal/metrics"
	"github.com/pkg/errors"
)

const (
	baseURL   = "https://api.podcastindex.org/api/1.0"
	userAgent = "Feedlr/1.0 (+https://feedlr.app)"
)

// Podcast is a search result for a podcast feed.
type Podcast struct {
	FeedURL      string
	Title        string
	Description  string
	ArtworkURL   string
	Author       string
	EpisodeCount int
}

type Client struct {
	key      string
	secret   string
	http     *http.Client
	recorder *metrics.Recorder
}

// NewClient returns a client, or nil when key/secret are not configured
// (the feature is optional and callers must handle a nil client).
func NewClient(key, secret string, recorder *metrics.Recorder, transport http.RoundTripper) *Client {
	key, secret = strings.TrimSpace(key), strings.TrimSpace(secret)
	if key == "" || secret == "" {
		return nil
	}
	return &Client{
		key:      key,
		secret:   secret,
		http:     &http.Client{Transport: transport, Timeout: 15 * time.Second},
		recorder: recorder,
	}
}

// SearchPodcasts searches the PodcastIndex catalog by term.
func (c *Client) SearchPodcasts(ctx context.Context, query string, limit int) ([]Podcast, error) {
	if limit < 1 {
		limit = 4
	}

	params := url.Values{}
	params.Set("q", query)
	params.Set("max", strconv.Itoa(limit))

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/search/byterm?"+params.Encode(), nil)
	if err != nil {
		return nil, err
	}
	date := strconv.FormatInt(time.Now().Unix(), 10)
	sum := sha1.Sum([]byte(c.key + c.secret + date))
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("X-Auth-Date", date)
	req.Header.Set("X-Auth-Key", c.key)
	req.Header.Set("Authorization", hex.EncodeToString(sum[:]))

	resp, err := c.http.Do(req)
	c.recorder.ObservePodcastAPICall("podcastindex", "search/byterm", err)
	if err != nil {
		return nil, errors.Wrap(err, "podcastindex request failed")
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, errors.Errorf("podcastindex search failed with status %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 5<<20))
	if err != nil {
		return nil, errors.Wrap(err, "podcastindex read failed")
	}
	var res struct {
		Feeds []apiFeed `json:"feeds"`
	}
	if err := json.Unmarshal(body, &res); err != nil {
		return nil, errors.Wrap(err, "podcastindex decode failed")
	}
	podcasts := make([]Podcast, 0, len(res.Feeds))
	for _, feed := range res.Feeds {
		if podcast, ok := feed.toPodcast(); ok {
			podcasts = append(podcasts, podcast)
		}
	}
	return podcasts, nil
}

type apiFeed struct {
	Title        string `json:"title"`
	URL          string `json:"url"`
	OriginalURL  string `json:"originalUrl"`
	Description  string `json:"description"`
	Author       string `json:"author"`
	OwnerName    string `json:"ownerName"`
	Image        string `json:"image"`
	Artwork      string `json:"artwork"`
	EpisodeCount int    `json:"episodeCount"`
}

func (f apiFeed) toPodcast() (Podcast, bool) {
	feedURL := f.URL
	if feedURL == "" {
		feedURL = f.OriginalURL
	}
	if feedURL == "" {
		return Podcast{}, false
	}

	author := f.Author
	if author == "" {
		author = f.OwnerName
	}

	artwork := f.Artwork
	if artwork == "" {
		artwork = f.Image
	}

	return Podcast{
		FeedURL:      feedURL,
		Title:        f.Title,
		Description:  f.Description,
		ArtworkURL:   artwork,
		Author:       author,
		EpisodeCount: f.EpisodeCount,
	}, true
}

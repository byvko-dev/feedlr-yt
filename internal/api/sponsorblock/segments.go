package sponsorblock

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
)

type Segment struct {
	Segment       []float64 `json:"segment"`
	UUID          string    `json:"UUID"`
	Category      string    `json:"category"`
	VideoDuration float64   `json:"videoDuration"`
	ActionType    string    `json:"actionType"`
	Locked        int       `json:"locked"`
	Votes         int       `json:"votes"`
	Description   string    `json:"description"`
}

// GetVideoSegmentsContext returns matching segments for a video, or none when disabled.
func (c *Client) GetVideoSegmentsContext(ctx context.Context, videoID string, categories ...Category) ([]Segment, error) {
	if c == nil {
		return nil, nil
	}
	if len(categories) == 0 {
		categories = []Category{Sponsor, SelfPromo, Interaction}
	}

	link, err := url.Parse(c.apiURL)
	if err != nil {
		return nil, fmt.Errorf("sponsorblock URL: %w", err)
	}
	link = link.JoinPath("skipSegments/")
	query := link.Query()
	query.Set("videoID", videoID)
	for _, category := range categories {
		query.Add("category", category.Value)
	}
	link.RawQuery = query.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link.String(), nil)
	if err != nil {
		return nil, err
	}
	res, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if os.IsTimeout(err) {
			return nil, ErrRequestTimeout
		}
		return nil, fmt.Errorf("sponsorblock request: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("sponsorblock: unexpected status code %d", res.StatusCode)
	}

	var segments []Segment
	if err := json.NewDecoder(res.Body).Decode(&segments); err != nil {
		return nil, fmt.Errorf("decode sponsorblock segments: %w", err)
	}

	return segments, nil
}

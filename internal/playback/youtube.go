package playback

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/cufee/feedlr-yt/internal/api/youtube/core"
)

func (s *Service) extract(ctx context.Context, id string) (*resolved, error) {
	data, err := s.core.Player(ctx, id, s.coreBaseURL)
	if err != nil {
		var failure *core.Error
		if errors.As(err, &failure) && failure.Code == "invalid_response" {
			return nil, ErrInvalidManifest
		}
		return nil, err
	}
	var p struct {
		Authenticated     bool
		RequestHeaders    map[string]string `json:"request_headers"`
		PlayabilityStatus struct{ Status string }
		VideoDetails      struct{ IsLive, IsUpcoming bool }
		StreamingData     struct{ HLSManifestURL, ExpiresInSeconds string }
	}
	if json.Unmarshal(data, &p) != nil {
		return nil, ErrInvalidManifest
	}
	if p.Authenticated || p.PlayabilityStatus.Status != "OK" || p.VideoDetails.IsUpcoming || p.StreamingData.HLSManifestURL == "" {
		return nil, errors.New("anonymous HLS unavailable")
	}
	base, expires, err := mediaURL(nil, p.StreamingData.HLSManifestURL)
	if err != nil {
		return nil, err
	}
	if seconds, err := strconv.ParseInt(p.StreamingData.ExpiresInSeconds, 10, 32); err == nil {
		if limit := s.now().Add(time.Duration(seconds) * time.Second); expires.IsZero() || limit.Before(expires) {
			expires = limit
		}
	}
	if expires.IsZero() {
		return nil, ErrInvalidManifest
	}
	if !expires.After(s.now().Add(2 * time.Minute)) {
		return nil, ErrExpired
	}
	response, err := s.request(ctx, http.MethodGet, base.String(), "", p.RequestHeaders)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, ErrInvalidManifest
	}
	r := &resolved{ExpiresAt: expires, IsLive: p.VideoDetails.IsLive, Headers: p.RequestHeaders}
	if err := r.parseMaster(base, response.Body); err != nil {
		return nil, err
	}
	return r, nil
}

// Only the core and playlists fetched from these origins can supply URLs.
// Relative references inherit the session's deadline; signed URLs can shorten it.
func mediaURL(base *url.URL, raw string) (*url.URL, time.Time, error) {
	if raw == "" || strings.ContainsAny(raw, "\r\n\\{}") {
		return nil, time.Time{}, ErrInvalidManifest
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, time.Time{}, ErrInvalidManifest
	}
	if base != nil && !u.IsAbs() {
		u = base.ResolveReference(u)
	}
	allowed := googleVideoHost.MatchString(u.Host) || (u.Host == "www.youtube.com" && u.Path == "/api/timedtext")
	if !allowed || u.Scheme != "https" || u.User != nil || u.Fragment != "" || u.Opaque != "" || u.Path == "" {
		return nil, time.Time{}, ErrInvalidManifest
	}
	expiry := u.Query().Get("expire")
	if _, tail, ok := strings.Cut(u.EscapedPath(), "/expire/"); ok {
		expiry, _, _ = strings.Cut(tail, "/")
	}
	if expiry == "" {
		return u, time.Time{}, nil
	}
	seconds, err := strconv.ParseInt(expiry, 10, 64)
	if err != nil {
		return nil, time.Time{}, ErrInvalidManifest
	}
	return u, time.Unix(seconds, 0).Add(-5 * time.Second), nil
}

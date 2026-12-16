package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/PuerkitoBio/goquery"
	"github.com/cufee/feedlr-yt/internal/database/models"
	"github.com/google/uuid"
)

func (c *Client) getAuthCache(ctx context.Context) (authData, error) {
	config, err := c.store.GetConfiguration(ctx, constStoreKey)
	if err != nil {
		return authData{}, err
	}
	var data authData
	err = json.Unmarshal(config.Data, &data)
	return data, err
}

func (c *Client) saveAuthCache(ctx context.Context, data authData) error {
	encoded, err := json.Marshal(data)
	if err != nil {
		return err
	}
	_, err = c.store.UpsertConfiguration(ctx, &models.AppConfiguration{ID: constStoreKey, Data: encoded, Version: 1})
	return err
}

func (c *Client) getClientID(ctx context.Context) (clientID, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, youtubeTVURL, nil)
	if err != nil {
		return clientID{}, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (ChromiumStylePlatform) Cobalt/Version")
	req.Header.Set("Referer", youtubeTVURL)
	req.Header.Set("Accept-Language", "en-US")

	res, err := c.http.Do(req)
	c.recorder.ObserveYouTubeOAuthCall("fetch_tv_page", err)
	if err != nil {
		return clientID{}, fmt.Errorf("fetch tv page: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return clientID{}, fmt.Errorf("tv page returned HTTP %d", res.StatusCode)
	}
	doc, err := goquery.NewDocumentFromReader(io.LimitReader(res.Body, 8<<20))
	if err != nil {
		return clientID{}, fmt.Errorf("parse tv page: %w", err)
	}
	src, ok := doc.Find(`script[id="base-js"]`).Attr("src")
	if !ok || !strings.HasPrefix(src, "/") {
		return clientID{}, fmt.Errorf("missing tv script path")
	}
	req, err = http.NewRequestWithContext(ctx, http.MethodGet, youtubeBaseURL+src, nil)
	if err != nil {
		return clientID{}, err
	}
	res, err = c.http.Do(req)
	c.recorder.ObserveYouTubeOAuthCall("fetch_tv_script", err)
	if err != nil {
		return clientID{}, fmt.Errorf("fetch tv script: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return clientID{}, fmt.Errorf("tv script returned HTTP %d", res.StatusCode)
	}
	script, err := io.ReadAll(io.LimitReader(res.Body, 16<<20))
	if err != nil {
		return clientID{}, fmt.Errorf("read tv script: %w", err)
	}
	group := regexClientIdentity.FindSubmatch(script)
	if len(group) < 3 {
		return clientID{}, fmt.Errorf("failed to find clientId in tv script body")
	}
	return clientID{ID: string(group[1]), Secret: string(group[2])}, nil
}

// OAuth returns structured errors (including authorization_pending) on HTTP 400.
func (c *Client) postOAuth(ctx context.Context, endpoint, operation, decodeMetric string, payload map[string]string, out any) error {
	encoded, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(encoded))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := c.http.Do(req)
	c.recorder.ObserveYouTubeOAuthCall(operation, err)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK && res.StatusCode != http.StatusBadRequest {
		return fmt.Errorf("%s returned HTTP %d", operation, res.StatusCode)
	}
	err = json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(out)
	c.recorder.ObserveYouTubeOAuthCall(decodeMetric, err)
	return err
}

func (c *Client) getDeviceAndUsercode(ctx context.Context, clientID string) (deviceAndUserCode, error) {
	payload := map[string]string{
		"client_id":    clientID,
		"scope":        "http://gdata.youtube.com https://www.googleapis.com/auth/youtube-paid-content",
		"device_id":    uuid.NewString(),
		"device_model": "ytlr::",
	}
	start := time.Now()
	var code deviceAndUserCode
	if err := c.postOAuth(ctx, authServerCodeURL, "request_device_code", "decode_device_code", payload, &code); err != nil {
		return deviceAndUserCode{}, err
	}
	if code.ErrorCode != "" || code.DeviceCode == "" || code.ExpiresIn <= 0 {
		return deviceAndUserCode{}, fmt.Errorf("invalid device code response: %s", code.ErrorCode)
	}
	code.ExpiresAt = start.Add(time.Second * time.Duration(code.ExpiresIn))
	return code, nil
}

func (c *Client) getAccessTokens(ctx context.Context, code deviceAndUserCode, id clientID) (AuthToken, error) {
	payload := map[string]string{
		"client_id":     id.ID,
		"client_secret": id.Secret,
		"code":          code.DeviceCode,
		"grant_type":    "http://oauth.net/grant_type/device/1.0",
	}
	interval := time.Second * time.Duration(max(1, code.Interval))
	for {
		select {
		case <-ctx.Done():
			return AuthToken{}, ctx.Err()
		case <-time.After(interval):
		}
		start := time.Now()
		var data oAuth2TokensResponse
		if err := c.postOAuth(ctx, authServerTokenURL, "poll_token", "poll_token_decode", payload, &data); err != nil {
			return AuthToken{}, err
		}
		switch data.Error {
		case "authorization_pending":
			continue
		case "slow_down":
			interval += 5 * time.Second
		default:
			return data.token(start)
		}
	}
}

func (c *Client) refreshAccessToken(ctx context.Context, client clientID, token AuthToken) (AuthToken, error) {
	payload := map[string]string{
		"client_id":     client.ID,
		"client_secret": client.Secret,
		"refresh_token": token.Refresh,
		"grant_type":    "refresh_token",
	}
	start := time.Now()
	var data oAuth2TokensResponse
	if err := c.postOAuth(ctx, authServerTokenURL, "refresh_token_request", "refresh_token_decode", payload, &data); err != nil {
		return AuthToken{}, err
	}
	return data.token(start)
}

func (data oAuth2TokensResponse) token(start time.Time) (AuthToken, error) {
	if data.Error != "" {
		return AuthToken{}, fmt.Errorf("youtube oauth: %s", data.Error)
	}
	if data.AccessToken == "" || data.ExpiresIn <= 0 {
		return AuthToken{}, fmt.Errorf("missing youtube access token or expiry")
	}
	return AuthToken{
		Type:       data.Type,
		Scope:      data.Scope,
		Access:     data.AccessToken,
		Refresh:    data.RefreshToken,
		Expiration: start.Add(time.Second * time.Duration(data.ExpiresIn)),
	}, nil
}

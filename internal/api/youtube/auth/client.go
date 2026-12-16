package auth

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cufee/feedlr-yt/internal/database/models"
	"github.com/cufee/feedlr-yt/internal/metrics"
	"github.com/rs/zerolog/log"
)

// ConfigurationStore persists only the device login, not user OAuth credentials.
type ConfigurationStore interface {
	GetConfiguration(context.Context, string) (*models.AppConfiguration, error)
	UpsertConfiguration(context.Context, *models.AppConfiguration) (*models.AppConfiguration, error)
}

type Client struct {
	http       *http.Client
	store      ConfigurationStore
	recorder   *metrics.Recorder
	webContext atomic.Pointer[WebPlayerRequestContext]

	// Only one login or refresh owns the session. Never hold mu during I/O.
	mu     sync.Mutex
	status authStatus
	data   authData
	done   chan struct{}
	cancel context.CancelFunc
}

func NewClientWithHTTPClient(store ConfigurationStore, httpClient *http.Client, recorder *metrics.Recorder) (*Client, error) {
	if store == nil || httpClient == nil {
		return nil, errors.New("youtube auth requires a configuration store and HTTP client")
	}
	return &Client{http: httpClient, store: store, recorder: recorder}, nil
}

func (c *Client) Close() error {
	c.mu.Lock()
	if c.cancel != nil {
		c.cancel()
	}
	c.mu.Unlock()
	c.http.CloseIdleConnections()
	return nil
}

func (c *Client) AuthStatus() authStatus {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.status
}

// beginLocked creates a completion signal that can be observed by any number
// of callers, including callers that stop waiting before authentication ends.
func (c *Client) beginLocked(ctx context.Context, status authStatus) (context.Context, <-chan struct{}) {
	ctx, c.cancel = context.WithCancel(ctx)
	c.status = status
	c.done = make(chan struct{})
	return ctx, c.done
}

func (c *Client) finish(data authData, status authStatus) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.data, c.status = data, status
	c.cancel()
	c.cancel = nil
	close(c.done)
	c.done = nil
}

func (c *Client) Token(ctx context.Context) (string, error) {
	token, err := c.accessToken(ctx)
	c.recorder.ObserveYouTubeOAuthCall("token", err)
	return token, err
}

func (c *Client) accessToken(ctx context.Context) (string, error) {
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		c.mu.Lock()
		if c.status == AuthStatusRefreshing {
			done := c.done
			c.mu.Unlock()
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-done:
				continue
			}
		}
		data := c.data
		if c.status != AuthStatusAuthenticated || data.Token.Access == "" {
			c.mu.Unlock()
			return "", errors.New("not authenticated")
		}
		if time.Now().Before(data.Token.Expiration) {
			c.mu.Unlock()
			return data.Token.Access, nil
		}
		ctx, _ := c.beginLocked(ctx, AuthStatusRefreshing)
		c.mu.Unlock()
		return c.refresh(ctx, data, AuthStatusAuthenticated)
	}
}

func (c *Client) refresh(ctx context.Context, data authData, onCancel authStatus) (string, error) {
	token, err := c.refreshAccessToken(ctx, data.Client, data.Token)
	c.recorder.ObserveYouTubeOAuthCall("refresh_access_token", err)
	if err != nil {
		// Cancellation must neither invalidate a session nor authenticate a stale cache.
		if ctx.Err() != nil {
			c.finish(data, onCancel)
		} else {
			c.finish(data, AuthStatusExpired)
		}
		return "", err
	}
	data.Token.Access, data.Token.Expiration = token.Access, token.Expiration
	if token.Refresh != "" {
		data.Token.Refresh = token.Refresh
	}
	c.authenticated(ctx, data)
	return data.Token.Access, nil
}

func (c *Client) authenticated(ctx context.Context, data authData) {
	err := c.saveAuthCache(ctx, data)
	c.recorder.ObserveYouTubeOAuthCall("save_auth_cache", err)
	if err != nil {
		log.Err(err).Msg("failed to save auth cache")
	}
	c.finish(data, AuthStatusAuthenticated)
}

// Authenticate refreshes a cached login synchronously, or polls for device
// approval until ctx is canceled or the device code expires. Check AuthStatus
// after the returned channel closes to distinguish success from expiration.
func (c *Client) Authenticate(ctx context.Context, skipCache bool) (<-chan struct{}, error) {
	c.mu.Lock()
	if c.done != nil {
		c.mu.Unlock()
		return nil, errors.New("auth already in progress")
	}
	ctx, done := c.beginLocked(ctx, AuthStatusStarted)
	c.mu.Unlock()

	if !skipCache {
		cache, err := c.getAuthCache(ctx)
		if !errors.Is(err, sql.ErrNoRows) {
			c.recorder.ObserveYouTubeOAuthCall("load_auth_cache", err)
			if err != nil {
				c.finish(authData{}, AuthStatusExpired)
				return nil, err
			}
			_, err = c.refresh(ctx, cache, AuthStatusExpired)
			c.recorder.ObserveYouTubeOAuthCall("authenticate_with_cache", err)
			if err != nil {
				return nil, err
			}
			return done, nil
		}
	}

	id, err := c.getClientID(ctx)
	c.recorder.ObserveYouTubeOAuthCall("get_client_id", err)
	if err != nil {
		c.recorder.ObserveYouTubeOAuthCall("authenticate_new_client", err)
		c.finish(authData{}, AuthStatusExpired)
		return nil, err
	}
	code, err := c.getDeviceAndUsercode(ctx, id.ID)
	c.recorder.ObserveYouTubeOAuthCall("get_device_user_code", err)
	c.recorder.ObserveYouTubeOAuthCall("authenticate_new_client", err)
	if err != nil {
		c.finish(authData{}, AuthStatusExpired)
		return nil, err
	}
	log.Info().Str("url", code.VerificationURL).Str("code", code.UserCode).Msg("Waiting for authentication")
	c.mu.Lock()
	c.status = AuthStatusPendingApproval
	c.mu.Unlock()
	go func() {
		ctx, cancel := context.WithDeadline(ctx, code.ExpiresAt)
		defer cancel()
		token, err := c.getAccessTokens(ctx, code, id)
		c.recorder.ObserveYouTubeOAuthCall("get_access_tokens", err)
		if err != nil {
			c.finish(authData{}, AuthStatusExpired)
			log.Err(err).Msg("failed to get access tokens")
			return
		}
		c.authenticated(ctx, authData{Client: id, Token: token})
	}()
	return done, nil
}

type AuthToken struct {
	Type       string
	Scope      string
	Access     string
	Refresh    string
	Expiration time.Time
}

type oAuth2TokensResponse struct {
	RefreshToken string `json:"refresh_token"`
	AccessToken  string `json:"access_token"`
	Scope        string `json:"scope"`
	Type         string `json:"token_type"`

	ExpiresIn int    `json:"expires_in"`
	Error     string `json:"error"`
}

type deviceAndUserCode struct {
	DeviceCode      string    `json:"device_code"`
	ExpiresIn       int       `json:"expires_in"`
	ExpiresAt       time.Time `json:"-"`
	Interval        int       `json:"interval"`
	UserCode        string    `json:"user_code"`
	VerificationURL string    `json:"verification_url"`
	ErrorCode       string    `json:"error_code"`
}

type clientID struct {
	ID     string `json:"id"`
	Secret string `json:"secret"`
}

type authData struct {
	Token  AuthToken `json:"token"`
	Client clientID  `json:"client"`
}

type authStatus int

const (
	AuthStatusNotStarted = iota
	AuthStatusStarted
	AuthStatusPendingApproval
	AuthStatusRefreshing
	AuthStatusAuthenticated
	AuthStatusExpired
)

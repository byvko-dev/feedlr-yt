package auth

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cufee/feedlr-yt/internal/database/models"
	"github.com/cufee/feedlr-yt/tests/mock"
)

func TestFailedRefreshDoesNotAuthenticateStaleCache(t *testing.T) {
	for name, resp := range map[string]*http.Response{
		"expired grant":  mock.Response(400, `{"error":"invalid_grant"}`),
		"unavailable":    mock.Response(503, `{"access_token":"new","expires_in":60}`),
		"truncated":      mock.Response(200, `{"access_token":"new",`),
		"missing expiry": mock.Response(200, `{"access_token":"new"}`),
		"missing token":  mock.Response(200, `{"expires_in":60}`),
	} {
		t.Run(name, func(t *testing.T) {
			store := &mock.AuthStore{}
			if err := store.UpsertConfiguration(t.Context(), models.AppConfiguration{Data: []byte(`{"token":{"Access":"stale","Refresh":"refresh"}}`)}); err != nil {
				t.Fatal(err)
			}
			c, err := NewClientWithHTTPClient(store, &http.Client{Transport: mock.Transport(func(*http.Request) (*http.Response, error) { return resp, nil })}, nil)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := c.Authenticate(t.Context(), false); err == nil || c.AuthStatus() != AuthStatusExpired {
				t.Fatalf("refresh: %v, status=%v", err, c.AuthStatus())
			}
			if token, err := c.Token(t.Context()); err == nil || token != "" {
				t.Fatal("failed refresh exposed a token")
			}
		})
	}
}

func TestDeviceLoginCancellationAndRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		attempts := 0
		polls := 0
		httpClient := &http.Client{Transport: mock.Transport(func(req *http.Request) (*http.Response, error) {
			status, body := 200, ""
			switch req.URL.Path {
			case "/tv":
				attempts++
				if attempts == 1 {
					return nil, errors.New("temporary network error")
				}
				body = `<script id="base-js" src="/base.js"></script>`
			case "/base.js":
				body = `clientId:"test",secret:"secret"`
			case "/o/oauth2/device/code":
				body = `{"device_code":"device","expires_in":60,"interval":5}`
			case "/o/oauth2/token":
				polls++
				switch polls {
				case 1:
					status, body = 400, `{"error":"authorization_pending"}`
				case 2:
					status, body = 400, `{"error":"slow_down"}`
				default:
					body = `{"access_token":"token","refresh_token":"refresh","expires_in":3600}`
				}
			default:
				t.Errorf("unexpected path %q", req.URL.Path)
			}
			return mock.Response(status, body), nil
		})}
		client, err := NewClientWithHTTPClient(&mock.AuthStore{}, httpClient, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := client.Authenticate(t.Context(), false); err == nil || client.AuthStatus() != AuthStatusExpired {
			t.Fatal("missing initial error")
		}
		ctx, cancel := context.WithCancel(t.Context())
		done, err := client.Authenticate(ctx, true)
		if err != nil || client.AuthStatus() != AuthStatusPendingApproval {
			t.Fatalf("could not retry device login: %v", err)
		}
		synctest.Wait()
		if _, err := client.Authenticate(ctx, true); err == nil {
			t.Fatal("concurrent device login accepted")
		}
		cancel()
		synctest.Wait()
		select {
		case _, open := <-done:
			if open || polls != 0 || client.AuthStatus() != AuthStatusExpired {
				t.Fatal("cancellation must close the channel and stop polling")
			}
		default:
			t.Fatal("device login didn't stop immediately")
		}
		start := time.Now()
		done, err = client.Authenticate(t.Context(), true)
		if err != nil {
			t.Fatal(err)
		}
		<-done
		if token, err := client.Token(t.Context()); err != nil || token != "token" || polls != 3 || time.Since(start) != 20*time.Second {
			t.Fatalf("device login after cancellation: %v, polls=%d, elapsed=%v", err, polls, time.Since(start))
		}
	})
}

func TestConcurrentTokenRequestsShareRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var requests atomic.Int32
		client, err := NewClientWithHTTPClient(&mock.AuthStore{}, &http.Client{Transport: mock.Transport(func(req *http.Request) (*http.Response, error) {
			requests.Add(1)
			time.Sleep(time.Second)
			return mock.Response(200, `{"access_token":"new","expires_in":3600}`), nil
		})}, nil)

		if err != nil {
			t.Fatal(err)
		}
		client.status = AuthStatusAuthenticated
		client.data.Token = AuthToken{Access: "old", Refresh: "refresh"}
		var wg sync.WaitGroup
		for range 12 {
			wg.Go(func() {
				if token, err := client.Token(t.Context()); err != nil || token != "new" {
					t.Errorf("did not receive refreshed token: %v", err)
				}
			})
		}
		wg.Wait()
		cached, err := client.getAuthCache(t.Context())
		if err != nil || cached.Token.Refresh != "refresh" || cached.Token.Access != "new" || requests.Load() != 1 {
			t.Fatalf("refresh did not preserve credentials: %v, requests=%d", err, requests.Load())
		}
	})
}

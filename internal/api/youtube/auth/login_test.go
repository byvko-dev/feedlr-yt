package auth

import (
	"context"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cufee/feedlr-yt/tests/mock"
	"github.com/matryer/is"
	"github.com/pkg/errors"
)

func TestLoginFlow(t *testing.T) {
	if os.Getenv("FEEDLR_INTEGRATION_TESTS") == "" {
		t.Skip("set FEEDLR_INTEGRATION_TESTS=1 to run integration tests against live services")
	}

	is := is.New(t)
	client, err := NewClientWithHTTPClient(&mock.AuthStore{}, &http.Client{Timeout: 15 * time.Second}, nil)
	is.NoErr(err)
	defer client.Close()

	// First obtain device approval, then refresh the cache through the same API used at startup.
	for _, skipCache := range []bool{true, false} {
		done, err := client.Authenticate(t.Context(), skipCache)
		is.NoErr(err)
		<-done
		is.Equal(client.AuthStatus(), authStatus(AuthStatusAuthenticated))
		token, err := client.Token(t.Context())
		is.NoErr(err)
		is.True(token != "")
	}
}

type authTransport func(*http.Request) (*http.Response, error)

func (f authTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestDeviceLoginCancellationAndRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		attempts := 0
		polls := 0
		httpClient := &http.Client{Transport: authTransport(func(req *http.Request) (*http.Response, error) {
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
				if polls == 1 {
					status, body = 400, `{"error":"authorization_pending"}`
				} else {
					body = `{"access_token":"token","refresh_token":"refresh","expires_in":3600}`
				}
			default:
				t.Errorf("unexpected path %q", req.URL.Path)
			}
			return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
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
		done, err = client.Authenticate(t.Context(), true)
		if err != nil {
			t.Fatal(err)
		}
		<-done
		if token, err := client.Token(t.Context()); err != nil || token != "token" || polls != 2 {
			t.Fatalf("device login after cancellation: %v, polls=%d", err, polls)
		}
	})
}

func TestConcurrentTokenRequestsShareRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var requests atomic.Int32
		client, err := NewClientWithHTTPClient(&mock.AuthStore{}, &http.Client{Transport: authTransport(func(req *http.Request) (*http.Response, error) {
			requests.Add(1)
			time.Sleep(time.Second)
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"access_token":"new","expires_in":3600}`))}, nil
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

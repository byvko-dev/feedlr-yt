package auth

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cufee/feedlr-yt/tests/mock"
)

func TestWebPlayerContextCachesOnlyValidResponses(t *testing.T) {
	const prefix = ")]}'\n"
	for name, resp := range map[string]*http.Response{
		"rate limited":      mock.Response(429, ""),
		"consent page":      mock.Response(200, "<html>Consent</html>"),
		"broken JSON":       mock.Response(200, prefix+`[[`),
		"missing config":    mock.Response(200, prefix+`[[0,1]]`),
		"wrong config type": mock.Response(200, prefix+`[[0,1,{}]]`),
		"wrong key type":    mock.Response(200, prefix+`[[0,1,[[],42]]]`),
		"missing device":    mock.Response(200, prefix+`[[0,1,[[],"key"]]]`),
		"short device":      mock.Response(200, prefix+`[[0,1,[[[1,2]],"key"]]]`),
	} {
		t.Run(name, func(t *testing.T) {
			calls := 0
			client := Client{http: &http.Client{Transport: mock.Transport(func(*http.Request) (*http.Response, error) {
				calls++
				if calls == 1 {
					return resp, nil
				}
				return mock.Response(200, prefix+`[[0,1,[[[0,1,2,"host",4,5,6,7,8,9,10,11,12,"visitor",14,15,"version"]],"key"]]]`), nil
			})}}
			if got, err := client.GetContext(t.Context()); err == nil || got != nil {
				t.Fatalf("accepted %+v", got)
			}
			for range 2 {
				got, err := client.GetContext(t.Context())
				if err != nil || got.ApiKey != "key" || calls != 2 {
					t.Fatalf("retry/cache: %+v, %v (%d requests)", got, err, calls)
				}
			}
		})
	}
}

func TestWebPlayerContextFetchHonorsCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := Client{http: &http.Client{Transport: mock.Transport(mock.Stall), Timeout: time.Minute}}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		time.AfterFunc(time.Second, cancel)
		if _, err := client.GetContext(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("context fetch: %v", err)
		}
	})
}

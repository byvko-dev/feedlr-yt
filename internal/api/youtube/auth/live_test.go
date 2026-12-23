package auth

import (
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/cufee/feedlr-yt/tests/mock"
)

func liveClient(t *testing.T) *Client {
	t.Helper()
	if os.Getenv("FEEDLR_INTEGRATION_TESTS") != "1" {
		t.Skip("set FEEDLR_INTEGRATION_TESTS=1 to contact YouTube")
	}
	c, err := NewClientWithHTTPClient(&mock.AuthStore{}, &http.Client{Timeout: 15 * time.Second}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func TestLiveWebPlayerContext(t *testing.T) {
	got, err := liveClient(t).GetContext(t.Context())
	if err != nil || got.ApiKey == "" {
		t.Fatalf("missing player context: %v", err)
	}
}

func TestLiveDeviceLoginAndRefresh(t *testing.T) {
	c := liveClient(t)
	for _, skipCache := range []bool{true, false} {
		done, err := c.Authenticate(t.Context(), skipCache)
		if err != nil {
			t.Fatal(err)
		}
		<-done
		if token, err := c.Token(t.Context()); err != nil || token == "" {
			t.Fatalf("token: %v", err)
		}
	}
}

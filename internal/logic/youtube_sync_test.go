package logic

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/cufee/feedlr-yt/internal/database"
	"github.com/cufee/feedlr-yt/internal/database/dbtest"
	"github.com/cufee/feedlr-yt/internal/netproxy"
	"github.com/matryer/is"
	"golang.org/x/oauth2"
)

// Keep the real clients and wire formats, but run handlers synchronously so
// retries and timeouts can use synctest without waiting on a socket.
type youtubeTransport struct{ http.Handler }

func (h youtubeTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Body != nil {
		defer r.Body.Close()
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w.Result(), nil
}

func TestYouTubeSyncOAuthReconnectPreservesRefreshToken(t *testing.T) {
	is := is.New(t)
	db, err := database.NewPostgresClient(dbtest.URL(t))
	is.NoErr(err)
	t.Cleanup(func() { db.Close() })
	_, err = db.CreateUser(t.Context(), "viewer", "viewer")
	is.NoErr(err)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.FormValue("code") == "first" {
			_, _ = w.Write([]byte(`{"access_token":"access","refresh_token":"refresh"}`))
			return
		}
		_, _ = w.Write([]byte(`{"access_token":"new-access"}`))
	}))
	t.Cleanup(proxy.Close)
	pool, err := netproxy.NewProxyPool(proxy.URL, nil)
	is.NoErr(err)
	t.Setenv("YOUTUBE_SYNC_ENCRYPTION_SECRET", "secret")
	t.Setenv("YOUTUBE_OAUTH_CLIENT_ID", "client")
	t.Setenv("YOUTUBE_OAUTH_CLIENT_SECRET", "client-secret")
	t.Setenv("YOUTUBE_OAUTH_REDIRECT_URL", "https://example.invalid/callback")
	s, err := NewYouTubeSyncService(db, pool, nil)
	is.NoErr(err)
	s.oauthConfig.Endpoint.TokenURL = "http://oauth.invalid/token"
	is.NoErr(s.CompleteOAuth(t.Context(), "viewer", "first"))
	is.NoErr(s.CompleteOAuth(t.Context(), "viewer", "reconnect"))
	account, err := db.GetYouTubeSyncAccountByUserID(t.Context(), "viewer")
	is.NoErr(err)
	refresh, err := s.decryptRefreshToken(account)
	is.NoErr(err)
	is.Equal(string(refresh), "refresh")
	account.UserID = "other"
	_, err = s.decryptRefreshToken(account)
	is.True(err != nil) // A copied token must not work for another account.
}

func TestYouTubeSyncRetriesFailedRefreshTokenRotation(t *testing.T) {
	is := is.New(t)
	failure := errors.New("persist failed")
	var writes []string
	src := &persistingRefreshTokenSource{
		ctx: t.Context(), currentRefreshToken: "old",
		next: oauth2.StaticTokenSource(&oauth2.Token{RefreshToken: "new"}),
		onRefreshToken: func(_ context.Context, token string) error {
			writes = append(writes, token)
			if len(writes) == 1 {
				return failure
			}
			return nil
		},
	}
	token, err := src.Token()
	is.True(errors.Is(err, failure) && token == nil)
	for range 2 {
		token, err = src.Token()
		is.NoErr(err)
		is.Equal(token.RefreshToken, "new")
	}
	is.Equal(writes, []string{"new", "new"})
}

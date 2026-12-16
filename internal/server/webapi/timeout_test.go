package webapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aarondl/null/v9"
	"github.com/cufee/feedlr-yt/internal/database"
	"github.com/cufee/feedlr-yt/internal/database/models"
	"github.com/cufee/feedlr-yt/internal/sessions"
	"go.laravel.com/auth"
	"go.laravel.com/routing"
	"go.laravel.com/web"
	"go.laravel.com/webtest"
)

func TestProviderRouteTimeouts(t *testing.T) {
	// Laravel pools timers and channels globally. They cannot cross a synctest bubble.
	if os.Getenv("FEEDLR_PROVIDER_TIMEOUT_CHILD") != "1" {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestProviderRouteTimeouts$", "-test.timeout=10s")
		cmd.Env = append(os.Environ(), "FEEDLR_PROVIDER_TIMEOUT_CHILD=1")
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("provider route test: %v\n%s", err, output)
		}
		return
	}
	synctest.Test(t, func(t *testing.T) {
		router := routing.New()
		api := &API{}
		api.Register(router.Middleware(web.MiddlewareFunc(func(r *web.Request, _ web.Next) *web.Response {
			// Simulate a minute of provider work plus middleware overhead.
			select {
			case <-r.Done():
			case <-time.After(61 * time.Second):
			}
			return web.NoContent()
		})))
		handler, err := router.Handler()
		if err != nil {
			t.Fatal(err)
		}
		client := webtest.New(t, &web.Kernel{Handler: handler, Errors: web.Errors{Render: RenderError}})
		for _, path := range []string{"/channels/show/refresh", "/playlists/import", "/playlists/list/sync"} {
			client.Post("/api/v1"+path, nil).AssertStatus(http.StatusNoContent)
		}
		client.Get("/api/v1/feed").AssertServiceUnavailable().AssertJSONPath("error.code", "service_unavailable")
		synctest.Wait()
	})
}

func TestFrameworkRequestTimeout(t *testing.T) {
	client := webtest.New(t, &web.Kernel{
		Handler: func(*web.Request) *web.Response { return web.Fail(&web.Error{Status: 408}) },
		Errors:  web.Errors{Render: RenderError},
	})
	client.Post("/api/v1/playlists/import", nil).AssertStatus(408).AssertJSONPath("error.code", "request_timeout")
}

type playbackSessionStore struct {
	database.SessionsClient
	delay time.Duration
}

func (s *playbackSessionStore) GetSessionReadOnly(ctx context.Context, id string) (*models.Session, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(s.delay):
		return &models.Session{ID: id, UserID: null.StringFrom("viewer"), ExpiresAt: time.Now().Add(time.Hour)}, nil
	}
}

func TestPlaybackDeadlineOnlyBoundsSessionLookup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &playbackSessionStore{}
		sc, err := sessions.New(store, nil)
		if err != nil {
			t.Fatal(err)
		}
		api := &API{sessions: sc}
		for _, tc := range []struct {
			path        string
			delay, wait time.Duration
			user        string
		}{
			{"/api/playback/token/media/0", time.Second, time.Second, "viewer"},
			{"/api/playback/token/media/0", 3 * time.Second, 2 * time.Second, ""},
			{"/api/videos/abcdefghijk/chapters", 3 * time.Second, 2 * time.Second, ""},
			{"/api/v1/feed", 3 * time.Second, 3 * time.Second, "viewer"},
		} {
			store.delay = tc.delay
			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			req.AddCookie(&http.Cookie{Name: "session_id", Value: "session"})
			start := time.Now()
			res := auth.Via(api.Identify).Optional().Handle(web.NewRequest(req), func(r *web.Request) *web.Response {
				if elapsed := time.Since(start); elapsed != tc.wait || viewer(r) != tc.user {
					t.Fatalf("%s: user %q after %s, want %q after %s", tc.path, viewer(r), elapsed, tc.user, tc.wait)
				}
				time.Sleep(time.Minute) // Playback outlives the lookup deadline.
				if r.Err() != nil {
					t.Fatalf("%s: lookup canceled the stream: %v", tc.path, r.Err())
				}
				return web.NoContent()
			})
			if res.Status != http.StatusNoContent {
				t.Fatalf("%s: guard returned %d", tc.path, res.Status)
			}
		}
	})
}

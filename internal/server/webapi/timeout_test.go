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

func TestFrameworkTimeoutResponses(t *testing.T) {
	for status, code := range map[int]string{408: "request_timeout", 503: "service_unavailable"} {
		client := webtest.New(t, &web.Kernel{
			Handler: func(*web.Request) *web.Response { return web.Fail(&web.Error{Status: status}) },
			Errors:  web.Errors{Render: RenderError},
		})
		client.Post("/api/v1/playlists/import", nil).AssertStatus(status).AssertJSONPath("error.code", code)
	}
}

type playbackSessionStore struct {
	database.SessionsClient
	lookup context.Context
}

func (s *playbackSessionStore) GetSessionReadOnly(ctx context.Context, id string) (*models.Session, error) {
	s.lookup = ctx
	return &models.Session{ID: id, UserID: null.StringFrom("viewer"), ExpiresAt: time.Now().Add(time.Hour)}, nil
}

func TestPlaybackDeadlineOnlyBoundsSessionLookup(t *testing.T) {
	store := &playbackSessionStore{}
	sc, err := sessions.New(store, nil)
	if err != nil {
		t.Fatal(err)
	}
	api := &API{sessions: sc}
	for _, path := range []string{"/api/playback/token/media/0", "/api/videos/abcdefghijk/chapters", "/api/v1/feed"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.AddCookie(&http.Cookie{Name: "session_id", Value: "session"})
		start := time.Now()
		res := auth.Via(api.Identify).Handle(web.NewRequest(req), func(r *web.Request) *web.Response {
			if viewer(r) != "viewer" || currentSession(r).ID() != "session" || r.Err() != nil {
				t.Fatalf("%s: expected a live, authenticated request", path)
			}
			deadline, bounded := store.lookup.Deadline()
			if path == "/api/v1/feed" {
				if bounded || store.lookup.Err() != nil {
					t.Fatal("unrelated API lookup inherited the playback timeout")
				}
			} else if !bounded || deadline.Before(start.Add(2*time.Second)) || deadline.After(time.Now().Add(2*time.Second)) || store.lookup.Err() != context.Canceled {
				t.Fatalf("%s: expected a released two-second lookup, got deadline %v and error %v", path, deadline, store.lookup.Err())
			}
			return web.NoContent()
		})
		if res.Status != http.StatusNoContent {
			t.Fatalf("%s: guard returned %d", path, res.Status)
		}
	}
}

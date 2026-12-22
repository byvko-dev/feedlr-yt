//go:build !dev

package main

import (
	"net/http/httptest"
	"testing"

	"github.com/cufee/feedlr-yt/commands"
	"github.com/cufee/feedlr-yt/internal/database"
	"github.com/cufee/feedlr-yt/internal/database/dbtest"
	"github.com/cufee/feedlr-yt/internal/logic"
	"github.com/cufee/feedlr-yt/internal/server"
	laravel "go.laravel.com"
	"go.laravel.com/config"
)

func productionApp(t *testing.T, host string) *laravel.App {
	t.Helper()
	t.Setenv("COOKIE_DOMAIN", host)
	t.Setenv("MAINTENANCE_MODE", "")
	store, err := database.NewPostgresClient(dbtest.URL(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	library := &logic.Library{DB: store, Podcasts: logic.NewPodcasts(nil, nil, nil)}
	t.Cleanup(library.Podcasts.Close)
	media := server.NewMedia(store, nil, nil, nil)
	t.Cleanup(media.Close)
	opts := laravel.Options{Env: config.NewEnv(map[string]string{"APP_ENV": "production", "COOKIE_DOMAIN": host})}
	if err := routes(&opts, library, commands.Tasks{}, media); err != nil {
		t.Fatal(err)
	}
	app, err := laravel.New(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Close() })
	return app
}

func TestProductionHostAndAPIBoundary(t *testing.T) {
	t.Setenv("FEEDLR_VITE_URL", "http://localhost:5173")
	app := productionApp(t, "reader.example.org")
	for _, tc := range []struct {
		method, url string
		status      int
	}{
		{"GET", "https://reader.example.org/api/v1/session", 200},
		{"GET", "https://other.example.org/api/v1/session", 400},
		{"POST", "https://reader.example.org/api/v1/watch-later/abcdef?_method=PUT", 404},
	} {
		r := httptest.NewRequest(tc.method, tc.url, nil)
		if tc.method == "GET" {
			r.Header.Set("Origin", "https://other.example.org")
		}
		w := httptest.NewRecorder()
		app.ServeHTTP(w, r)
		if w.Code != tc.status || w.Header().Get("Access-Control-Allow-Origin") != "" {
			t.Errorf("%s %s: %d %v %s", tc.method, tc.url, w.Code, w.Header(), w.Body)
		}
	}
}

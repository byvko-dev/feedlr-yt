package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/cufee/feedlr-yt/commands"
	"github.com/cufee/feedlr-yt/internal/api/openrouter"
	"github.com/cufee/feedlr-yt/internal/api/podcastindex"
	"github.com/cufee/feedlr-yt/internal/api/sponsorblock"
	"github.com/cufee/feedlr-yt/internal/api/youtube"
	"github.com/cufee/feedlr-yt/internal/api/youtube/auth"
	"github.com/cufee/feedlr-yt/internal/database"
	"github.com/cufee/feedlr-yt/internal/database/migrations"
	"github.com/cufee/feedlr-yt/internal/logic"
	"github.com/cufee/feedlr-yt/internal/metrics"
	"github.com/cufee/feedlr-yt/internal/netproxy"
	"github.com/cufee/feedlr-yt/internal/server"
	"github.com/cufee/feedlr-yt/internal/server/webapi"
	"github.com/cufee/feedlr-yt/internal/sessions"
	"github.com/go-webauthn/webauthn/webauthn"
	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/console"
	"go.laravel.com/db"
	"go.laravel.com/db/postgres"
	"go.laravel.com/middleware"
	"go.laravel.com/web"
	"golang.org/x/sync/errgroup"
)

func main() {
	if err := run(); err != nil {
		slog.Error("Feedlr stopped", "error", err)
		os.Exit(1)
	}
}

func run() error {
	env := config.ReadEnv(config.Root())
	if err := env.Export(); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	options := laravel.Options{Env: env, Drivers: []db.Driver{postgres.Driver}, Migrations: migrations.All}
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "migrate-sqlite":
			migrateSQLite(os.Args[2:])
			return nil
		case "serve", "route:list", "schedule:list", "schedule:run", "schedule:work":
		default:
			// Migration and maintenance commands don't need a built SPA or provider credentials.
			app, err := laravel.New(options)
			if err != nil {
				return err
			}
			defer app.Close()
			return app.Run(ctx)
		}
	}
	return start(ctx, options)
}

func start(ctx context.Context, options laravel.Options) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	workers, ctx := errgroup.WithContext(ctx)
	var command string
	if len(os.Args) > 1 {
		command = os.Args[1]
	}
	env := options.Env
	url := env.Require("DATABASE_URL")
	maxConnections := env.Int("DB_MAX_CONNECTIONS", 10)
	if err := env.Err(); err != nil {
		return err
	}
	conn, err := db.Open(db.Config{URL: url, MaxConnections: maxConnections}, postgres.Driver)
	if err != nil {
		return err
	}
	defer conn.Close()
	options.DB = conn
	store := database.New(conn)
	recorder := metrics.New()
	pool, err := netproxy.NewProxyPool(env.String("YOUTUBE_PROXY_URLS"), recorder)
	if err != nil {
		return err
	}
	transport := netproxy.NewTransport()
	defer transport.CloseIdleConnections()
	index := podcastindex.NewClient(env.String("PODCASTINDEX_API_KEY"), env.String("PODCASTINDEX_API_SECRET"), recorder, transport)
	library := &logic.Library{
		DB: store, Metrics: recorder,
		Sponsor:  sponsorblock.NewClient(env.String("SPONSORBLOCK_API_URL"), transport),
		Podcasts: logic.NewPodcastsWithTransport(index, openrouter.NewFromEnvironment(transport), recorder, transport),
	}
	var device *auth.Client
	if key := env.String("YOUTUBE_API_KEY"); key != "" {
		client := pool.NewYouTubeHTTPClient(15 * time.Second)
		device, err = auth.NewClientWithHTTPClient(store, client, recorder)
		if err != nil {
			return err
		}
		defer device.Close()
		library.YouTube, err = youtube.NewClientWithHTTPClient(key, device, client, recorder)
		if err != nil {
			return err
		}
	}
	tasks := commands.Tasks{
		Library: library, ReplicaID: logic.NewReplicaID(), Lifetime: ctx,
		Standalone: command == "schedule:work" || command == "schedule:run",
	}
	tasks.Sync, err = logic.NewYouTubeSyncService(store, pool, recorder)
	if err != nil {
		return err
	}
	if tasks.Sync != nil && maxConnections == 1 {
		return errors.New("YouTube sync requires DB_MAX_CONNECTIONS >= 2 for its advisory lock and queries")
	}
	tasks.TV, err = logic.NewYouTubeTVSyncService(store, library.YouTube, library.Sponsor, tasks.ReplicaID, pool, recorder)
	if err != nil {
		return err
	}
	options.Services = laravel.BuildServices(func(*config.Env, *laravel.App) commands.Tasks { return tasks })
	options.Schedule = commands.Schedule
	media := server.NewMedia(store, library.YouTube, recorder)
	defer media.Close()
	if err := routes(&options, library, index, tasks, media); err != nil {
		return err
	}
	app, err := laravel.New(options)
	if err != nil {
		return err
	}
	defer app.Close()
	shutdown := sync.OnceFunc(func() {
		if tasks.TV != nil {
			tasks.TV.Shutdown()
		}
		library.Podcasts.Close()
	})
	stopShutdown := context.AfterFunc(ctx, shutdown)
	defer shutdown()
	defer stopShutdown()
	if command != "" && command != "serve" && !tasks.Standalone {
		return app.Run(ctx)
	}
	if err := conn.Pool().PingContext(ctx); err != nil {
		return err
	}
	if device != nil {
		done, err := device.Authenticate(ctx, env.Bool("YOUTUBE_API_SKIP_AUTH_CACHE", false))
		if err != nil {
			return err
		}
		go func() {
			<-done
			if ctx.Err() == nil && device.AuthStatus() != auth.AuthStatusAuthenticated {
				slog.Warn("YouTube device authorization expired")
			}
		}()
	}
	if tasks.Standalone {
		return app.Run(ctx)
	}
	if err := prepareViewer(ctx, store); err != nil {
		return err
	}
	if library.YouTube != nil {
		media.Warm()
	}
	if tasks.TV != nil {
		boot, cancel := context.WithTimeout(ctx, 15*time.Second)
		if err := tasks.TV.RunLifecycleTick(boot); err != nil {
			slog.Warn("TV lifecycle", "error", err)
		}
		if err := tasks.TV.RunConnectionTick(boot); err != nil {
			slog.Warn("TV connections", "error", err)
		}
		cancel()
		workers.Go(func() error { tasks.TV.RunCommandLoop(ctx); return nil })
	}
	if !development {
		library.StartPodcastProcessingWorkers()
		workers.Go(func() error { return app.Call(ctx, console.New(nil, os.Stdout, os.Stderr), "schedule:work") })
	}
	workers.Go(func() error { return serveMetrics(ctx, env, recorder.Handler()) })
	workers.Go(func() error {
		defer cancel()
		if command == "serve" {
			return app.Run(ctx)
		}
		return app.Serve(ctx, ":"+env.String("PORT", "3000"))
	})
	return workers.Wait()
}

func routes(options *laravel.Options, library *logic.Library, index *podcastindex.Client, tasks commands.Tasks, media *server.Media) error {
	sc, err := sessions.New(library.DB, library.Metrics)
	if err != nil {
		return err
	}
	ui, err := server.NewFrontend(assets(), library)
	if err != nil {
		return err
	}
	host := options.Env.String("COOKIE_DOMAIN", "localhost:3000")
	scheme := "https://"
	domain, _, _ := strings.Cut(host, ":")
	if domain == "localhost" {
		scheme = "http://"
	}
	options.Configure = func(cfg *config.Config, env *config.Env) {
		cfg.App.URL = env.String("APP_URL", scheme+host)
		// The embedded frontend is the only source of public files.
		cfg.Filesystems = config.Filesystems{Default: "local", Disks: map[string]config.Disk{
			"local": config.LocalDisk{Root: "storage/app/private"},
		}}
	}
	options.Middleware = func(m *laravel.Middleware, _ *config.Config) {
		// Feedlr has a same-origin JSON API with explicit HTTP verbs.
		m.Global.Remove(middleware.HandleCORS{}, middleware.SpoofMethods{})
	}
	wa, err := webauthn.New(&webauthn.Config{
		RPDisplayName: "Feedlr", RPID: domain, RPOrigins: []string{scheme + host},
		Timeouts: webauthn.TimeoutsConfig{
			Login:        webauthn.TimeoutConfig{Enforce: true, Timeout: time.Minute, TimeoutUVD: time.Minute},
			Registration: webauthn.TimeoutConfig{Enforce: true, Timeout: 5 * time.Minute, TimeoutUVD: 5 * time.Minute},
		},
	})
	if err != nil {
		return err
	}
	if development {
		wa = nil
	}
	api := webapi.New(library, sc, wa, index, tasks.Sync, tasks.TV)
	options.Routes = server.Routes(ui, api, media, identify(api))
	options.Errors = web.Errors{Render: webapi.RenderError}
	return nil
}

func serveMetrics(ctx context.Context, env *config.Env, handler http.Handler) error {
	addr := env.String("METRICS_PORT", "9090")
	if !strings.Contains(addr, ":") {
		addr = ":" + addr
	}
	mux := http.NewServeMux()
	mux.Handle("/"+strings.TrimLeft(env.String("METRICS_PATH", "metrics"), "/"), handler)
	srv := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	stop := context.AfterFunc(ctx, func() { _ = srv.Close() })
	defer stop()
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

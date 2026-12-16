package commands

import (
	"context"
	"database/sql"
	"errors"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cufee/feedlr-yt/internal/api/youtube"
	"github.com/cufee/feedlr-yt/internal/database"
	"github.com/cufee/feedlr-yt/internal/database/dbtest"
	"github.com/cufee/feedlr-yt/internal/database/models"
	"github.com/cufee/feedlr-yt/internal/logic"
	"github.com/cufee/feedlr-yt/internal/metrics"
	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/laraveltest"
	"go.laravel.com/schedule"
)

type scheduleDB struct {
	database.Client
}

func (db *scheduleDB) GetChannelsForUpdate(context.Context) ([]string, error) {
	return nil, errors.New("refresh query failed")
}

func scheduleApp(t *testing.T, tasks Tasks) *laraveltest.Client {
	t.Helper()
	return laraveltest.New(t, laravel.Options{
		Env:      config.NewEnv(map[string]string{"APP_ENV": "testing"}),
		Services: laravel.BuildServices(func(*config.Env, *laravel.App) Tasks { return tasks }),
		Schedule: Schedule,
	})
}

func TestScheduleDefaults(t *testing.T) {
	t.Setenv("VIDEO_CACHE_UPDATE_CRON", "")
	t.Setenv("PODCAST_CACHE_UPDATE_CRON", "")
	t.Setenv("PLAYLIST_SYNC_CRON", "")
	t.Setenv("YOUTUBE_SYNC_ENCRYPTION_SECRET", "test")
	t.Setenv("YOUTUBE_OAUTH_CLIENT_ID", "test")
	t.Setenv("YOUTUBE_OAUTH_CLIENT_SECRET", "test")
	t.Setenv("YOUTUBE_OAUTH_REDIRECT_URL", "https://example.org/oauth")
	db := &scheduleDB{}
	sync, err := logic.NewYouTubeSyncService(db, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	app := scheduleApp(t, Tasks{Library: &logic.Library{DB: db, YouTube: &youtube.Client{}}, Sync: sync, ReplicaID: "a"})
	app.Command("schedule:list --json").AssertSuccessful().
		AssertOutputContains(`"expression":"0 0 * * *","command":"cache_all_channels_with_videos"`).
		AssertOutputContains(`"expression":"0 */6 * * *","command":"cache_all_podcast_episodes"`).
		AssertOutputContains(`"expression":"*/30 * * * *","command":"youtube_sync_run_tick"`).
		AssertOutputMissing("youtube_tv_sync")
}

func TestKeylessReplicaOmitsChannelRefresh(t *testing.T) {
	app := scheduleApp(t, Tasks{Library: &logic.Library{DB: &scheduleDB{}}})
	app.Command("schedule:list --json").AssertSuccessful().
		AssertOutputMissing("cache_all_channels_with_videos").
		AssertOutputContains("cache_all_podcast_episodes")
}

func TestStandaloneScheduleOmitsTVConnectionsButKeepsLifecycle(t *testing.T) {
	app := scheduleApp(t, Tasks{
		Library: &logic.Library{DB: &scheduleDB{}}, TV: &logic.YouTubeTVSyncService{}, Standalone: true,
	})
	app.Command("schedule:list --json").AssertSuccessful().
		AssertOutputContains("youtube_tv_sync_lifecycle_tick").
		AssertOutputMissing("youtube_tv_sync_connection_tick")
}

func TestScheduleAcrossReplicas(t *testing.T) {
	t.Setenv("VIDEO_CACHE_UPDATE_CRON", "* * * * *")
	t.Setenv("PODCAST_CACHE_UPDATE_CRON", "")
	t.Setenv("YOUTUBE_SYNC_ENCRYPTION_SECRET", "test")
	url := dbtest.URL(t)
	recorder := metrics.New()
	// Leave less than 15 seconds so schedule:run doesn't wait for a repeat.
	slot := time.Date(2026, 1, 1, 3, 0, 59, 0, time.UTC)
	replica := func(id string) *laraveltest.Client {
		client, err := database.NewPostgresClient(url)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { client.Close() })
		db := &scheduleDB{Client: client}
		tv, err := logic.NewYouTubeTVSyncService(db, nil, nil, id, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(tv.Shutdown)
		return scheduleApp(t, Tasks{
			Library: &logic.Library{DB: db, YouTube: &youtube.Client{}, Metrics: recorder}, TV: tv, ReplicaID: id,
		}).TravelTo(slot)
	}
	a, b := replica("a"), replica("b")
	a.Command("schedule:list --json").AssertSuccessful().AssertOutputContains(`"repeat_seconds":15`).AssertOutputMissing("youtube_sync_run_tick")
	a.Command("schedule:run").AssertFailed().AssertErrorOutputContains("refresh query failed").AssertErrorOutputContains("cleanup_expired_playlist_items")
	b.Command("schedule:run").AssertSuccessful()

	// Count executions across both replicas, not skipped claims.
	w := httptest.NewRecorder()
	recorder.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	for _, want := range []string{
		`feedlr_background_tasks_total{outcome="success",task="youtube_tv_sync_connection_tick"} 2`,
		`feedlr_background_tasks_total{outcome="success",task="youtube_tv_sync_lifecycle_tick"} 1`,
		`feedlr_background_tasks_total{outcome="error",task="cache_all_channels_with_videos"} 1`,
		`feedlr_video_refresh_operations_total{operation="cache_all_channels_fetch_channels",outcome="error"} 1`,
	} {
		if !strings.Contains(w.Body.String(), want+"\n") {
			t.Errorf("missing metric %s", want)
		}
	}
	// The failed run released its lease but consumed its slot.
	b.Travel(time.Minute).Command("schedule:run").AssertFailed().AssertErrorOutputContains("refresh query failed")
}

type lostLeaseDB struct {
	database.Client
	finished bool
}

func (*lostLeaseDB) ClaimBackgroundJobRun(context.Context, string, time.Time, string, time.Duration) (bool, error) {
	return true, nil
}

func (*lostLeaseDB) RenewBackgroundJobRun(context.Context, string, time.Time, string, time.Duration) (bool, error) {
	return false, nil
}

func (db *lostLeaseDB) FinishBackgroundJobRun(ctx context.Context, _ string, _ time.Time, _ string) error {
	deadline, ok := ctx.Deadline()
	db.finished = ctx.Err() == nil && ok && time.Until(deadline) <= leaseTimeout
	return ctx.Err()
}

type shutdownDB struct {
	lostLeaseDB
	shutdown context.CancelFunc
	started  atomic.Int32
	canceled atomic.Int32
}

func (db *shutdownDB) waitForShutdown(ctx context.Context) error {
	// Cancel only once both the claimed refresh and unclaimed TV tick are in flight.
	if db.started.Add(1) == 2 {
		db.shutdown()
	}
	select {
	case <-ctx.Done():
		db.canceled.Add(1)
		return ctx.Err()
	case <-time.After(2 * time.Second):
		return errors.New("shutdown did not cancel the job")
	}
}

func (db *shutdownDB) GetChannelsForUpdate(ctx context.Context) ([]string, error) {
	return nil, db.waitForShutdown(ctx)
}

func (db *shutdownDB) ListEnabledYouTubeTVSyncAccounts(ctx context.Context, _ int) ([]*database.YouTubeTVSyncAccount, error) {
	return nil, db.waitForShutdown(ctx)
}

func TestShutdownCancelsDetachedRefreshAndTVTick(t *testing.T) {
	t.Setenv("VIDEO_CACHE_UPDATE_CRON", "* * * * *")
	t.Setenv("PODCAST_CACHE_UPDATE_CRON", "")
	t.Setenv("YOUTUBE_SYNC_ENCRYPTION_SECRET", "test")
	lifetime, shutdown := context.WithCancel(t.Context())
	defer shutdown()
	db := &shutdownDB{shutdown: shutdown}
	tv, err := logic.NewYouTubeTVSyncService(db, nil, nil, "a", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(tv.Shutdown)
	app := scheduleApp(t, Tasks{Library: &logic.Library{DB: db, YouTube: &youtube.Client{}}, TV: tv, ReplicaID: "a", Lifetime: lifetime})
	app.TravelTo(time.Date(2026, 1, 1, 3, 1, 59, 0, time.UTC))
	app.Command("schedule:run").AssertFailed().AssertErrorOutputContains("context canceled")
	if db.canceled.Load() != 2 || !db.finished {
		t.Fatalf("canceled=%d, released with bounded context=%v", db.canceled.Load(), db.finished)
	}
}

type slowSweepDB struct {
	lostLeaseDB
	queried atomic.Int32
	renewed int
}

func (db *slowSweepDB) RenewBackgroundJobRun(context.Context, string, time.Time, string, time.Duration) (bool, error) {
	db.renewed++
	return true, nil
}

func (*slowSweepDB) SubscribedPodcastShowChannelIDs(ctx context.Context) ([]string, error) {
	// The first ten feeds will finish just after the old five-minute cutoff.
	time.Sleep(5*time.Minute - 500*time.Millisecond)
	return make([]string, 11), ctx.Err()
}

func (db *slowSweepDB) GetPodcastShow(context.Context, string) (*models.PodcastShow, error) {
	db.queried.Add(1)
	time.Sleep(750 * time.Millisecond)
	return nil, sql.ErrNoRows
}

func TestLongSweepRenewsLeaseAndReachesTrailingFeeds(t *testing.T) {
	t.Setenv("VIDEO_CACHE_UPDATE_CRON", "")
	t.Setenv("PODCAST_CACHE_UPDATE_CRON", "* * * * *")
	db := &slowSweepDB{}
	app := scheduleApp(t, Tasks{Library: &logic.Library{DB: db}, ReplicaID: "a"})
	app.TravelTo(time.Date(2026, 1, 1, 3, 1, 0, 0, time.UTC))
	ctx := context.WithoutCancel(app.Context())
	s := schedule.New(schedule.Config{})
	Schedule(ctx, s)
	if err := s.Check(); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		if _, err := s.Run(ctx, nil); err != nil {
			t.Fatal(err)
		}
		if db.queried.Load() != 11 || db.renewed == 0 || !db.finished {
			t.Fatalf("queried=%d renewed=%d finished=%v", db.queried.Load(), db.renewed, db.finished)
		}
	})
}

func TestLostLeaseCancelsRefreshAndReleasesClaim(t *testing.T) {
	db := &lostLeaseDB{}
	tasks := Tasks{Library: &logic.Library{DB: db}, ReplicaID: "a"}
	ctx := context.WithoutCancel(scheduleApp(t, tasks).Context())
	synctest.Test(t, func(t *testing.T) {
		var started atomic.Int32
		err := tasks.runOnce(ctx, "refresh", 0, func(ctx context.Context) error {
			return tasks.refreshChannels(ctx, "cache_all_channels", make([]string, 20), time.Minute, func(ctx context.Context, _ string) error {
				started.Add(1)
				<-ctx.Done()
				return ctx.Err()
			})
		})
		if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "lost lease") || !db.finished || started.Load() != 10 {
			t.Fatalf("err=%v finished=%v started=%d", err, db.finished, started.Load())
		}
	})
}

package commands

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/cufee/feedlr-yt/internal/logic"
	laravel "go.laravel.com"
	"go.laravel.com/date"
	"go.laravel.com/schedule"
	"golang.org/x/sync/errgroup"
)

type Tasks struct {
	Library    *logic.Library
	Sync       *logic.YouTubeSyncService
	TV         *logic.YouTubeTVSyncService
	ReplicaID  string
	Lifetime   context.Context
	Standalone bool
}

func Schedule(ctx context.Context, s *schedule.Schedule) {
	t := laravel.ServicesOf[*Tasks](ctx)
	once := func(name string, timeout time.Duration, run func(context.Context) error) *schedule.Task {
		return s.Call(name, func(ctx context.Context) error {
			return t.runOnce(ctx, name, timeout, run)
		})
	}

	// Bound each feed, not the sweep: a fixed cutoff can starve the last feeds.
	if t.Library.YouTube != nil {
		once("cache_all_channels_with_videos", 0, t.cacheAllChannelsWithVideos).
			Cron(cmp.Or(os.Getenv("VIDEO_CACHE_UPDATE_CRON"), "0 0 * * *"))
	}
	once("cache_all_podcast_episodes", 0, t.cacheAllPodcastEpisodes).
		Cron(cmp.Or(os.Getenv("PODCAST_CACHE_UPDATE_CRON"), "0 */6 * * *"))
	once("cleanup_expired_playlist_items", time.Minute, t.cleanupExpiredPlaylistItems).DailyAt("03:00")
	once("delete_expired_replica_state", time.Minute, t.Library.DB.DeleteExpiredReplicaState).EveryTenMinutes()

	if t.Sync != nil {
		once("youtube_sync_run_tick", 5*time.Minute, t.Sync.RunSyncTick).
			Cron(cmp.Or(os.Getenv("PLAYLIST_SYNC_CRON"), "*/30 * * * *"))
	}
	if t.TV != nil {
		once("youtube_tv_sync_lifecycle_tick", time.Minute, t.TV.RunLifecycleTick).EveryFifteenMinutes()
	}
	// Only serving replicas have a command loop to handle owned TV accounts.
	if t.TV != nil && !t.Standalone {
		const connection = "youtube_tv_sync_connection_tick"
		s.Call(connection, func(ctx context.Context) error {
			ctx, done := t.workContext(ctx)
			defer done()
			if err := ctx.Err(); err != nil {
				return err
			}
			ctx, cancel := context.WithTimeout(ctx, time.Minute)
			defer cancel()
			err := cmp.Or(t.TV.RunConnectionTick(ctx), ctx.Err())
			t.Library.Metrics.ObserveBackgroundTask(connection, err)
			return err
		}).EveryFifteenSeconds()
	}
}

// Laravel detaches in-flight tasks from schedule:work cancellation. Keep the
// task's application scope, but stop its work on process shutdown.
func (t *Tasks) workContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if t.Lifetime == nil {
		return ctx, func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(t.Lifetime, cancel)
	if t.Lifetime.Err() != nil {
		cancel() // AfterFunc runs asynchronously even if shutdown already began.
	}
	return ctx, func() {
		stop()
		cancel()
	}
}

const (
	jobLease       = 2 * time.Minute
	jobRenewPeriod = 30 * time.Second
	leaseTimeout   = 10 * time.Second
)

// runOnce uses the scheduler's UTC minute as the slot across replicas. A
// running task renews its lease so a later slot cannot start over it.
func (t *Tasks) runOnce(ctx context.Context, name string, timeout time.Duration, run func(context.Context) error) (err error) {
	ctx, done := t.workContext(ctx)
	defer done()
	if err := ctx.Err(); err != nil {
		return err
	}
	db := t.Library.DB
	slot := date.Now(ctx).UTC().Truncate(time.Minute)
	claimCtx, cancel := context.WithTimeout(ctx, leaseTimeout)
	claimed, err := db.ClaimBackgroundJobRun(claimCtx, name, slot, t.ReplicaID, jobLease)
	cancel()
	if err != nil {
		return fmt.Errorf("claim %s: %w", name, err)
	}
	if !claimed {
		return nil
	}

	// Renew until the task actually returns, even if it needs time to unwind
	// after its deadline. A failed renewal cancels the task via the group.
	leaseCtx, stop := context.WithCancel(ctx)
	lease, taskCtx := errgroup.WithContext(leaseCtx)
	lease.Go(func() error {
		ticker := time.NewTicker(jobRenewPeriod)
		defer ticker.Stop()
		for {
			select {
			case <-leaseCtx.Done():
				return nil
			case <-ticker.C:
				renewCtx, cancel := context.WithTimeout(leaseCtx, leaseTimeout)
				ok, err := db.RenewBackgroundJobRun(renewCtx, name, slot, t.ReplicaID, jobLease)
				cancel()
				if leaseCtx.Err() != nil {
					return nil
				}
				if err != nil {
					return fmt.Errorf("renew %s: %w", name, err)
				}
				if !ok {
					return fmt.Errorf("lost lease for %s", name)
				}
			}
		}
	})
	defer func() {
		stop()
		if leaseErr := lease.Wait(); leaseErr != nil {
			err = errors.Join(err, leaseErr)
		}
		// Release even if the task was canceled, after the last renewal ends.
		finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), leaseTimeout)
		defer cancel()
		if finishErr := db.FinishBackgroundJobRun(finishCtx, name, slot, t.ReplicaID); finishErr != nil {
			err = errors.Join(err, fmt.Errorf("finish %s: %w", name, finishErr))
		}
		t.Library.Metrics.ObserveBackgroundTask(name, err)
	}()
	if timeout > 0 {
		taskCtx, cancel = context.WithTimeout(taskCtx, timeout)
		defer cancel()
	}
	return cmp.Or(run(taskCtx), taskCtx.Err())
}

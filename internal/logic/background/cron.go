package background

import (
	"context"
	"log"
	"os"
	"time"

	"github.com/cufee/feedlr-yt/internal/database"
	"github.com/cufee/feedlr-yt/internal/logic"
	"github.com/cufee/feedlr-yt/internal/metrics"
	"github.com/cufee/feedlr-yt/internal/utils"
	"github.com/go-co-op/gocron/v2"
)

// StartCronTasks schedules background work on this replica. Jobs wrapped in
// once run on a single replica per scheduled slot; the rest run everywhere.
func StartCronTasks(db database.Client, sync *logic.YouTubeSyncService, tvSync *logic.YouTubeTVSyncService) (gocron.Scheduler, error) {
	logic.StartPodcastProcessingWorkers(db)
	s, err := gocron.NewScheduler(gocron.WithLocation(time.UTC))
	if err != nil {
		return nil, err
	}
	started := false
	defer func() {
		if !started {
			_ = s.Shutdown()
		}
	}()

	_, err = s.NewJob(gocron.CronJob(utils.MustGetEnv("VIDEO_CACHE_UPDATE_CRON"), false), gocron.NewTask(once(db, "cache_all_channels_with_videos", func() {
		runErr := CacheAllChannelsWithVideos(db)
		metrics.ObserveBackgroundTask("cache_all_channels_with_videos", runErr)
		if runErr != nil {
			log.Printf("CacheAllChannelsWithVideos: %v", runErr)
		}
	})))
	if err != nil {
		return nil, err
	}

	podcastCron := os.Getenv("PODCAST_CACHE_UPDATE_CRON")
	if podcastCron == "" {
		podcastCron = "0 */6 * * *"
	}

	_, err = s.NewJob(gocron.CronJob(podcastCron, false), gocron.NewTask(once(db, "cache_all_podcast_episodes", func() {
		runErr := CacheAllPodcastEpisodes(db)
		metrics.ObserveBackgroundTask("cache_all_podcast_episodes", runErr)
		if runErr != nil {
			log.Printf("CacheAllPodcastEpisodes: %v", runErr)
		}
	})))
	if err != nil {
		return nil, err
	}

	// Daily cleanup of expired playlist items (runs at 3 AM UTC)
	_, err = s.NewJob(gocron.CronJob("0 3 * * *", false), gocron.NewTask(once(db, "cleanup_expired_playlist_items", func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		deleted, err := db.CleanupExpiredPlaylistItems(ctx)
		metrics.ObserveBackgroundTask("cleanup_expired_playlist_items", err)
		if err != nil {
			log.Printf("CleanupExpiredPlaylistItems: %v", err)
		} else if deleted > 0 {
			log.Printf("CleanupExpiredPlaylistItems: deleted %d expired items", deleted)
		}
	})))
	if err != nil {
		return nil, err
	}

	_, err = s.NewJob(gocron.CronJob("*/10 * * * *", false), gocron.NewTask(once(db, "delete_expired_replica_state", func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		err := db.DeleteExpiredReplicaState(ctx)
		metrics.ObserveBackgroundTask("delete_expired_replica_state", err)
		if err != nil {
			log.Printf("DeleteExpiredReplicaState: %v", err)
		}
	})))
	if err != nil {
		return nil, err
	}

	if sync != nil {
		playlistCron := os.Getenv("PLAYLIST_SYNC_CRON")
		if playlistCron == "" {
			playlistCron = "*/30 * * * *"
		}

		_, err = s.NewJob(gocron.CronJob(playlistCron, false), gocron.NewTask(once(db, "youtube_sync_run_tick", func() {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute*5)
			defer cancel()

			runErr := sync.RunSyncTick(ctx)
			metrics.ObserveBackgroundTask("youtube_sync_run_tick", runErr)
			if runErr != nil {
				log.Printf("RunSyncTick: %v", runErr)
			}
		})))
		if err != nil {
			return nil, err
		}
	}

	if tvSync != nil {
		// Every replica claims free TV accounts; a short interval lets another
		// replica take over soon after one stops.
		_, err = s.NewJob(gocron.DurationJob(15*time.Second), gocron.NewTask(func() {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()

			runErr := tvSync.RunConnectionTick(ctx)
			metrics.ObserveBackgroundTask("youtube_tv_sync_connection_tick", runErr)
			if runErr != nil {
				log.Printf("RunConnectionTick: %v", runErr)
			}
		}))
		if err != nil {
			return nil, err
		}

		_, err = s.NewJob(gocron.CronJob("*/15 * * * *", false), gocron.NewTask(once(db, "youtube_tv_sync_lifecycle_tick", func() {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()

			runErr := tvSync.RunLifecycleTick(ctx)
			metrics.ObserveBackgroundTask("youtube_tv_sync_lifecycle_tick", runErr)
			if runErr != nil {
				log.Printf("RunLifecycleTick: %v", runErr)
			}
		})))
		if err != nil {
			return nil, err
		}
	}

	if tvSync != nil {
		go tvSync.RunCommandLoop(context.Background())
	}

	s.Start()
	started = true
	return s, nil
}

const (
	jobLease       = 2 * time.Minute
	jobRenewPeriod = 30 * time.Second
)

// once runs task on one replica per scheduled minute. Cron fires every replica
// near the same minute boundary, so rounding to the nearest minute names the
// same slot despite small clock differences. A run in progress keeps renewing
// its lease, so a slow run is never overlapped; a replica that dies mid-run
// stops renewing and the lease expires.
func once(db database.ReplicaClient, name string, task func()) func() {
	return func() {
		slot := time.Now().UTC().Add(30 * time.Second).Truncate(time.Minute)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		claimed, err := db.ClaimBackgroundJobRun(ctx, name, slot, logic.ReplicaID, jobLease)
		cancel()
		if err != nil {
			log.Printf("%s: claim failed: %v", name, err)
			return
		}
		if !claimed {
			return
		}
		done := make(chan struct{})
		renewed := make(chan struct{})
		go func() {
			defer close(renewed)
			ticker := time.NewTicker(jobRenewPeriod)
			defer ticker.Stop()
			for {
				select {
				case <-done:
					return
				case <-ticker.C:
					ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
					if _, err := db.RenewBackgroundJobRun(ctx, name, slot, logic.ReplicaID, jobLease); err != nil {
						log.Printf("%s: lease renewal failed: %v", name, err)
					}
					cancel()
				}
			}
		}()
		defer func() {
			close(done)
			<-renewed
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := db.FinishBackgroundJobRun(ctx, name, slot, logic.ReplicaID); err != nil {
				log.Printf("%s: finish failed: %v", name, err)
			}
		}()
		task()
	}
}

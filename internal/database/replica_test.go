package database

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/matryer/is"
)

func TestBackgroundJobRunsOncePerSlotAcrossReplicas(t *testing.T) {
	is, ctx := is.New(t), t.Context()
	clients := newTestClients(t, 2)
	slot := time.Date(2026, 12, 13, 3, 0, 0, 0, time.UTC)
	next := slot.Add(15 * time.Minute)
	owners := []string{"a", "b"}
	wins := concurrently(t, 2, func(i int) (bool, error) {
		return clients[i].ClaimBackgroundJobRun(ctx, "cache", slot, owners[i], time.Minute)
	})
	is.True(wins[0] != wins[1])
	i := slices.Index(wins, true)
	c, peer := clients[i], clients[1-i]
	owner, other := owners[i], owners[1-i]
	accept, reject := wantResult(t, true), wantResult(t, false)
	accept(c.ClaimBackgroundJobRun(ctx, "other-job", slot, other, time.Minute))
	reject(peer.RenewBackgroundJobRun(ctx, "cache", slot, other, time.Minute))
	is.NoErr(peer.FinishBackgroundJobRun(ctx, "cache", slot, other))
	reject(peer.ClaimBackgroundJobRun(ctx, "cache", next, other, time.Minute))
	accept(c.RenewBackgroundJobRun(ctx, "cache", slot, owner, time.Minute))
	is.NoErr(c.FinishBackgroundJobRun(ctx, "cache", slot, owner))
	reject(peer.ClaimBackgroundJobRun(ctx, "cache", slot, other, time.Minute))
	accept(peer.ClaimBackgroundJobRun(ctx, "cache", next, other, time.Minute))
	reject(peer.RenewBackgroundJobRun(ctx, "cache", slot, other, time.Minute))

	_, err := c.conn.Exec(ctx, `UPDATE background_job_runs SET locked_until = now() - interval '1 second' WHERE name = 'cache'`)
	is.NoErr(err)
	accept(c.ClaimBackgroundJobRun(ctx, "cache", next.Add(15*time.Minute), owner, time.Minute))
}

func seedTVAccount(t *testing.T, c *postgresClient, userID string) {
	t.Helper()
	is := is.New(t)
	_, err := c.CreateUser(t.Context(), userID, userID)
	is.NoErr(err)
	is.NoErr(c.UpsertYouTubeTVSyncCredentials(t.Context(), userID, "screen", "Living Room", []byte("token"), "hash"))
}

func TestTVSyncLeaseHasOneOwnerAndEndsOnDisableOrRepair(t *testing.T) {
	is, ctx := is.New(t), t.Context()
	clients := newTestClients(t, 2)
	accept, reject := wantResult(t, true), wantResult(t, false)
	seedTVAccount(t, clients[0], "viewer")
	reject(clients[1].YouTubeTVReceiverOnline(ctx, "viewer", time.Minute))
	owners := []string{"a", "b"}
	wins := concurrently(t, 2, func(i int) (bool, error) {
		return clients[i].ClaimYouTubeTVSyncLease(ctx, "viewer", owners[i], time.Minute)
	})
	is.True(wins[0] != wins[1])
	i := slices.Index(wins, true)
	c, peer := clients[i], clients[1-i]
	owner, other := owners[i], owners[1-i]
	accept(c.ClaimYouTubeTVSyncLease(ctx, "viewer", owner, time.Minute))
	accept(c.RenewYouTubeTVSyncLease(ctx, "viewer", owner, time.Minute, true))
	accept(peer.YouTubeTVReceiverOnline(ctx, "viewer", time.Minute))
	reject(peer.YouTubeTVReceiverOnline(ctx, "viewer", 0))
	is.NoErr(peer.SetYouTubeTVSyncAccountEnabled(ctx, "viewer", false))
	reject(c.RenewYouTubeTVSyncLease(ctx, "viewer", owner, time.Minute, true))
	is.NoErr(peer.SetYouTubeTVSyncAccountEnabled(ctx, "viewer", true))
	reject(peer.ClaimYouTubeTVSyncLease(ctx, "viewer", other, time.Minute))

	// Re-pairing ends the old lease immediately.
	is.NoErr(peer.UpsertYouTubeTVSyncCredentials(ctx, "viewer", "screen-2", "Den", []byte("token-2"), "hash"))
	reject(c.RenewYouTubeTVSyncLease(ctx, "viewer", owner, time.Minute, true))
	accept(peer.ClaimYouTubeTVSyncLease(ctx, "viewer", other, time.Minute))
	accept(peer.RenewYouTubeTVSyncLease(ctx, "viewer", other, time.Minute, true))
	_, err := c.conn.Exec(ctx, `UPDATE youtube_tv_sync_accounts SET lease_until = now() - interval '1 second'`)
	is.NoErr(err)
	reject(c.YouTubeTVReceiverOnline(ctx, "viewer", time.Minute))
	accept(c.ClaimYouTubeTVSyncLease(ctx, "viewer", owner, time.Minute))
	reject(peer.RenewYouTubeTVSyncLease(ctx, "viewer", other, time.Minute, false))
	is.NoErr(peer.ReleaseYouTubeTVSyncLease(ctx, "viewer", other))
	accept(c.RenewYouTubeTVSyncLease(ctx, "viewer", owner, time.Minute, false))
	is.NoErr(c.ReleaseYouTubeTVSyncLease(ctx, "viewer", owner))
	accept(peer.ClaimYouTubeTVSyncLease(ctx, "viewer", other, time.Minute))
}

func TestTVCommandsReachOnlyTheOwnerOnce(t *testing.T) {
	is, ctx := is.New(t), t.Context()
	clients := newTestClients(t, 2)
	c, peer := clients[0], clients[1]
	seedTVAccount(t, c, "viewer")
	seedTVAccount(t, c, "someone-else")
	id, err := c.CreateYouTubeTVCommand(ctx, "viewer", "video", 12.5)
	is.NoErr(err)
	got, err := peer.ClaimYouTubeTVCommands(ctx, []string{"someone-else"}, time.Minute)
	is.NoErr(err)
	is.Equal(len(got), 0)
	claims := concurrently(t, 2, func(i int) ([]YouTubeTVCommand, error) {
		return clients[i].ClaimYouTubeTVCommands(ctx, []string{"viewer"}, time.Minute)
	})
	is.Equal(slices.Concat(claims...), []YouTubeTVCommand{{ID: id, UserID: "viewer", VideoID: "video", Position: 12.5}})
	wantResult(t, false)(c.ExpireYouTubeTVCommand(ctx, id))
	is.NoErr(peer.FinishYouTubeTVCommand(ctx, id, YouTubeTVCommandOffline, ""))
	status, _, err := c.GetYouTubeTVCommand(ctx, id)
	is.NoErr(err)
	is.Equal(status, YouTubeTVCommandOffline)

	late, err := c.CreateYouTubeTVCommand(ctx, "viewer", "video", 0)
	is.NoErr(err)
	wantResult(t, true)(c.ExpireYouTubeTVCommand(ctx, late))
	old, err := c.CreateYouTubeTVCommand(ctx, "viewer", "video", 0)
	is.NoErr(err)
	_, err = c.conn.Exec(ctx, `UPDATE youtube_tv_commands SET created_at = now() - interval '2 hours' WHERE id = ?`, old)
	is.NoErr(err)
	got, err = peer.ClaimYouTubeTVCommands(ctx, []string{"viewer"}, time.Minute)
	is.NoErr(err)
	is.Equal(len(got), 0) // withdrawn and abandoned commands
	is.NoErr(peer.DeleteExpiredReplicaState(ctx))
	_, _, err = c.GetYouTubeTVCommand(ctx, old)
	is.True(errors.Is(err, sql.ErrNoRows))
	status, _, err = c.GetYouTubeTVCommand(ctx, late)
	is.NoErr(err)
	is.Equal(status, YouTubeTVCommandExpired)
}

func TestPlaybackSessionsAreSharedUntilExpiry(t *testing.T) {
	is, ctx := is.New(t), t.Context()
	clients := newTestClients(t, 2)
	expires := time.Now().Add(time.Hour).UTC().Truncate(time.Microsecond)
	is.NoErr(clients[0].SavePlaybackSession(ctx, "s1", "viewer", []byte("<MPD/>"), []byte(`[{"URL":"u"}]`), expires))
	is.NoErr(clients[0].SavePlaybackSession(ctx, "old", "viewer", []byte("<MPD/>"), []byte("[]"), time.Now().Add(-time.Minute)))
	is.NoErr(clients[1].DeleteExpiredReplicaState(ctx))
	_, _, _, _, err := clients[0].GetPlaybackSession(ctx, "old")
	is.True(errors.Is(err, sql.ErrNoRows))
	user, manifest, resources, gotExpiry, err := clients[1].GetPlaybackSession(ctx, "s1")
	is.NoErr(err)
	is.Equal(user, "viewer")
	is.Equal(string(manifest), "<MPD/>")
	is.Equal(string(resources), `[{"URL":"u"}]`)
	is.True(gotExpiry.Equal(expires))
}

func TestAdvisoryLockSerializesReplicas(t *testing.T) {
	clients := newTestClients(t, 2)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	const key = "youtube_sync:viewer"
	failed := errors.New("sync failed")
	done := make(chan error, 1)
	err := clients[0].WithAdvisoryLock(ctx, key, func() error {
		go func() {
			done <- clients[1].WithAdvisoryLock(ctx, key, func() error { return nil })
		}()
		waitForBlockedQuery(t, clients[0])
		return failed
	})
	if err != failed {
		t.Fatalf("callback failure lost: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("lock not released after failed sync: %v", err)
	}
}

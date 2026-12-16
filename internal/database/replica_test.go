package database

import (
	"bytes"
	"context"
	"database/sql"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestBackgroundJobRunsOncePerSlotAcrossReplicas(t *testing.T) {
	clients := newTestClients(t, 2)
	ctx := context.Background()
	slot := time.Date(2026, 12, 13, 3, 0, 0, 0, time.UTC)

	var wins atomic.Int32
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			ok, err := clients[i%2].ClaimBackgroundJobRun(ctx, "cache", slot, []string{"a", "b"}[i%2], time.Minute)
			if err != nil {
				t.Error(err)
			}
			if ok {
				wins.Add(1)
			}
		})
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("%d replicas ran the same slot", wins.Load())
	}

	next := slot.Add(15 * time.Minute)
	if ok, _ := clients[1].ClaimBackgroundJobRun(ctx, "cache", next, "b", time.Minute); ok {
		t.Fatal("next slot started while the previous run still held its lease")
	}
	if ok, _ := clients[0].ClaimBackgroundJobRun(ctx, "other-job", slot, "b", time.Minute); !ok {
		t.Fatal("jobs with different names must not share slots")
	}
	var owner string
	if err := clients[0].conn.SelectOneInto(ctx, &owner, `SELECT owner FROM background_job_runs WHERE name = 'cache'`); err != nil {
		t.Fatal(err)
	}
	if err := clients[0].FinishBackgroundJobRun(ctx, "cache", slot, owner); err != nil {
		t.Fatal(err)
	}
	if ok, _ := clients[1].ClaimBackgroundJobRun(ctx, "cache", slot, "b", time.Minute); ok {
		t.Fatal("a finished slot ran again")
	}
	if ok, _ := clients[1].ClaimBackgroundJobRun(ctx, "cache", next, "b", time.Minute); !ok {
		t.Fatal("next slot did not run after the previous run finished")
	}

	// A replica that dies mid-run stops renewing; its lease expires.
	later := next.Add(15 * time.Minute)
	if _, err := clients[0].conn.Exec(ctx, `UPDATE background_job_runs SET locked_until = now() - interval '1 second' WHERE name = 'cache'`); err != nil {
		t.Fatal(err)
	}
	if ok, _ := clients[1].RenewBackgroundJobRun(ctx, "cache", later, "b", time.Minute); ok {
		t.Fatal("renewed a slot it never claimed")
	}
	if ok, _ := clients[0].ClaimBackgroundJobRun(ctx, "cache", later, "a", time.Minute); !ok {
		t.Fatal("expired run blocked the next slot")
	}
}

func seedTVAccount(t *testing.T, c *postgresClient, userID string) {
	t.Helper()
	ctx := context.Background()
	if _, err := c.CreateUser(ctx, userID, userID); err != nil {
		t.Fatal(err)
	}
	if err := c.UpsertYouTubeTVSyncCredentials(ctx, userID, "screen", "Living Room", []byte("token"), "hash"); err != nil {
		t.Fatal(err)
	}
}

func TestTVSyncLeaseHasOneOwnerAndEndsOnDisableOrRepair(t *testing.T) {
	clients := newTestClients(t, 2)
	ctx := context.Background()
	seedTVAccount(t, clients[0], "viewer")
	if online, err := clients[1].YouTubeTVReceiverOnline(ctx, "viewer", time.Minute); online || err != nil {
		t.Fatalf("unclaimed account presence = %v, %v", online, err)
	}

	var owners []string
	var mu sync.Mutex
	var wg sync.WaitGroup
	for i, owner := range []string{"a", "b", "a", "b"} {
		wg.Go(func() {
			ok, err := clients[i%2].ClaimYouTubeTVSyncLease(ctx, "viewer", owner, time.Minute)
			if err != nil {
				t.Error(err)
			}
			if ok {
				mu.Lock()
				owners = append(owners, owner)
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	// The winner may also renew through a second claim; nobody else may claim.
	for _, o := range owners {
		if o != owners[0] {
			t.Fatalf("two replicas held the lease: %v", owners)
		}
	}
	owner, other := owners[0], map[string]string{"a": "b", "b": "a"}[owners[0]]

	if ok, _ := clients[1].RenewYouTubeTVSyncLease(ctx, "viewer", owner, time.Minute, true); !ok {
		t.Fatal("owner could not renew")
	}
	if online, _ := clients[1].YouTubeTVReceiverOnline(ctx, "viewer", time.Minute); !online {
		t.Fatal("published presence not visible to other replicas")
	}
	if online, _ := clients[1].YouTubeTVReceiverOnline(ctx, "viewer", 0); online {
		t.Fatal("stale presence reported online")
	}

	if err := clients[0].SetYouTubeTVSyncAccountEnabled(ctx, "viewer", false); err != nil {
		t.Fatal(err)
	}
	if ok, _ := clients[1].RenewYouTubeTVSyncLease(ctx, "viewer", owner, time.Minute, true); ok {
		t.Fatal("renewal succeeded after the account was disabled")
	}
	if err := clients[0].SetYouTubeTVSyncAccountEnabled(ctx, "viewer", true); err != nil {
		t.Fatal(err)
	}
	if ok, _ := clients[1].ClaimYouTubeTVSyncLease(ctx, "viewer", other, time.Minute); ok {
		t.Fatal("claimed over a live lease")
	}
	// Pairing again drops the lease so the old connection stops.
	if err := clients[0].UpsertYouTubeTVSyncCredentials(ctx, "viewer", "screen-2", "Den", []byte("token-2"), "hash"); err != nil {
		t.Fatal(err)
	}
	if ok, _ := clients[1].RenewYouTubeTVSyncLease(ctx, "viewer", owner, time.Minute, true); ok {
		t.Fatal("renewal survived re-pairing")
	}
	if ok, _ := clients[1].ClaimYouTubeTVSyncLease(ctx, "viewer", other, time.Minute); !ok {
		t.Fatal("free lease not claimable")
	}
	// An expired lease is taken over; the old owner learns at renewal.
	if _, err := clients[0].conn.Exec(ctx, `UPDATE youtube_tv_sync_accounts SET lease_until = now() - interval '1 second'`); err != nil {
		t.Fatal(err)
	}
	if online, _ := clients[0].YouTubeTVReceiverOnline(ctx, "viewer", time.Minute); online {
		t.Fatal("expired owner still reported online")
	}
	if ok, _ := clients[0].ClaimYouTubeTVSyncLease(ctx, "viewer", owner, time.Minute); !ok {
		t.Fatal("expired lease not taken over")
	}
	if ok, _ := clients[1].RenewYouTubeTVSyncLease(ctx, "viewer", other, time.Minute, false); ok {
		t.Fatal("previous owner renewed after takeover")
	}
	if err := clients[1].ReleaseYouTubeTVSyncLease(ctx, "viewer", other); err != nil {
		t.Fatal(err)
	}
	if ok, _ := clients[0].RenewYouTubeTVSyncLease(ctx, "viewer", owner, time.Minute, false); !ok {
		t.Fatal("a stale release removed the new owner's lease")
	}
}

func TestTVCommandsReachOnlyTheOwnerOnce(t *testing.T) {
	clients := newTestClients(t, 2)
	ctx := context.Background()
	seedTVAccount(t, clients[0], "viewer")
	seedTVAccount(t, clients[0], "someone-else")
	if _, _, err := clients[0].GetYouTubeTVCommand(ctx, "missing"); err != sql.ErrNoRows {
		t.Fatalf("missing command: got %v, want sql.ErrNoRows", err)
	}

	id, err := clients[0].CreateYouTubeTVCommand(ctx, "viewer", "dQw4w9WgXcQ", 12.5)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := clients[1].ClaimYouTubeTVCommands(ctx, []string{"someone-else"}, time.Minute); len(got) != 0 {
		t.Fatalf("command delivered to a replica without the connection: %+v", got)
	}
	var claims [2][]YouTubeTVCommand
	var wg sync.WaitGroup
	for i := range clients {
		wg.Go(func() {
			var claimErr error
			claims[i], claimErr = clients[i].ClaimYouTubeTVCommands(ctx, []string{"viewer"}, time.Minute)
			if claimErr != nil {
				t.Error(claimErr)
			}
		})
	}
	wg.Wait()
	all := append(claims[0], claims[1]...)
	if len(all) != 1 || all[0].ID != id || all[0].UserID != "viewer" || all[0].VideoID != "dQw4w9WgXcQ" || all[0].Position != 12.5 {
		t.Fatalf("claims = %+v", claims)
	}
	if expired, _ := clients[0].ExpireYouTubeTVCommand(ctx, id); expired {
		t.Fatal("requester withdrew a command already running")
	}
	if err := clients[1].FinishYouTubeTVCommand(ctx, id, YouTubeTVCommandOffline, ""); err != nil {
		t.Fatal(err)
	}
	if status, _, _ := clients[0].GetYouTubeTVCommand(ctx, id); status != YouTubeTVCommandOffline {
		t.Fatalf("status = %q", status)
	}

	// A withdrawn command can no longer be claimed.
	late, _ := clients[0].CreateYouTubeTVCommand(ctx, "viewer", "dQw4w9WgXcQ", 0)
	if expired, _ := clients[0].ExpireYouTubeTVCommand(ctx, late); !expired {
		t.Fatal("pending command not withdrawn")
	}
	if got, _ := clients[1].ClaimYouTubeTVCommands(ctx, []string{"viewer"}, time.Minute); len(got) != 0 {
		t.Fatalf("withdrawn command claimed: %+v", got)
	}
}

func TestPlaybackSessionsAreSharedUntilExpiry(t *testing.T) {
	clients := newTestClients(t, 2)
	ctx := context.Background()
	expires := time.Now().Add(time.Hour).UTC().Truncate(time.Microsecond)
	if err := clients[0].SavePlaybackSession(ctx, "s1", "viewer", []byte("<MPD/>"), []byte(`[{"URL":"u"}]`), expires); err != nil {
		t.Fatal(err)
	}
	user, manifest, resources, gotExpiry, err := clients[1].GetPlaybackSession(ctx, "s1")
	if err != nil || user != "viewer" || !bytes.Equal(manifest, []byte("<MPD/>")) || string(resources) != `[{"URL":"u"}]` || !gotExpiry.Equal(expires) {
		t.Fatalf("session = %q %q %q %v %v", user, manifest, resources, gotExpiry, err)
	}
	if err := clients[0].SavePlaybackSession(ctx, "old", "viewer", []byte("<MPD/>"), []byte("[]"), time.Now().Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := clients[1].DeleteExpiredReplicaState(ctx); err != nil {
		t.Fatal(err)
	}
	if _, _, _, _, err := clients[0].GetPlaybackSession(ctx, "old"); err != sql.ErrNoRows {
		t.Fatalf("expired session: got %v, want sql.ErrNoRows", err)
	}
	if _, _, _, _, err := clients[0].GetPlaybackSession(ctx, "s1"); err != nil {
		t.Fatalf("live session deleted: %v", err)
	}
}

func TestAdvisoryLockSerializesReplicas(t *testing.T) {
	clients := newTestClients(t, 2)
	ctx := context.Background()
	var inside, maxInside atomic.Int32
	var wg sync.WaitGroup
	for i := range 6 {
		wg.Go(func() {
			err := clients[i%2].WithAdvisoryLock(ctx, "youtube_sync:viewer", func() error {
				n := inside.Add(1)
				if n > maxInside.Load() {
					maxInside.Store(n)
				}
				time.Sleep(20 * time.Millisecond)
				inside.Add(-1)
				return nil
			})
			if err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if maxInside.Load() != 1 {
		t.Fatalf("%d holders at once", maxInside.Load())
	}
}

package logic

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/cufee/feedlr-yt/internal/api/youtube/lounge"
	"github.com/cufee/feedlr-yt/internal/database"
	"github.com/cufee/feedlr-yt/internal/database/dbtest"
)

// tvReplicas returns two services sharing one database, as two replicas would.
func tvReplicas(t *testing.T, loungeURL string, client *http.Client) (a, b *YouTubeTVSyncService, db database.Client) {
	t.Helper()
	t.Setenv("YOUTUBE_SYNC_ENCRYPTION_SECRET", "secret")
	url := dbtest.URL(t)
	services := make([]*YouTubeTVSyncService, 2)
	clients := make([]database.Client, 2)
	for i, id := range []string{"replica-a", "replica-b"} {
		db, err := database.NewPostgresClient(url)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		clients[i] = db
		services[i], err = NewYouTubeTVSyncService(db, nil, nil, id, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		services[i].lounge = lounge.NewClientWithBaseURL(client, loungeURL, nil)
		t.Cleanup(services[i].Shutdown)
	}
	ctx := context.Background()
	if _, err := clients[0].CreateUser(ctx, "viewer", "viewer"); err != nil {
		t.Fatal(err)
	}
	if err := clients[0].UpsertYouTubeTVSyncCredentials(ctx, "viewer", "screen", "Living Room", []byte("token"), "other-secret"); err != nil {
		t.Fatal(err)
	}
	return services[0], services[1], clients[0]
}

func hasWorker(s *YouTubeTVSyncService, userID string) bool {
	s.workersMu.Lock()
	defer s.workersMu.Unlock()
	_, ok := s.workers[userID]
	return ok
}

type pendingTVLease struct {
	database.ReplicaClient
	claiming chan struct{}
	released chan struct{}
}

func (l *pendingTVLease) ClaimYouTubeTVSyncLease(ctx context.Context, _, _ string, _ time.Duration) (bool, error) {
	close(l.claiming)
	<-ctx.Done()
	return true, nil // The claim committed just before cancellation.
}

func (l *pendingTVLease) ReleaseYouTubeTVSyncLease(context.Context, string, string) error {
	close(l.released)
	return nil
}

func TestTVShutdownReleasesInFlightClaim(t *testing.T) {
	lease := &pendingTVLease{claiming: make(chan struct{}), released: make(chan struct{})}
	s := &YouTubeTVSyncService{
		db:       &mockTVSyncStore{account: &database.YouTubeTVSyncAccount{UserID: "viewer", SyncEnabled: true}},
		replicas: lease, workers: map[string]*tvSyncWorker{},
	}
	s.kickConnectionTick()
	select {
	case <-lease.claiming:
	case <-time.After(time.Second):
		t.Fatal("kick never attempted a claim")
	}
	s.Shutdown()
	select {
	case <-lease.released:
	default:
		t.Fatal("shutdown returned before releasing the lease")
	}
	if hasWorker(s, "viewer") {
		t.Fatal("worker outlived shutdown")
	}
}

func TestTVSyncAccountRunsOnOneReplicaAndMovesOnShutdownOrDisable(t *testing.T) {
	a, b, _ := tvReplicas(t, "http://127.0.0.1:1", &http.Client{})
	ctx := context.Background()

	// Connecting fails (the token cannot be decrypted), so the worker keeps the
	// lease while it waits to reconnect, like a TV that is temporarily off.
	if err := a.RunConnectionTick(ctx); err != nil {
		t.Fatal(err)
	}
	if err := b.RunConnectionTick(ctx); err != nil {
		t.Fatal(err)
	}
	if !hasWorker(a, "viewer") || hasWorker(b, "viewer") {
		t.Fatalf("workers: a=%v b=%v, want only a", hasWorker(a, "viewer"), hasWorker(b, "viewer"))
	}

	a.Shutdown()
	if err := a.RunConnectionTick(ctx); err != nil || hasWorker(a, "viewer") {
		t.Fatalf("stopped replica restarted a worker: %v", err)
	}
	if err := b.RunConnectionTick(ctx); err != nil {
		t.Fatal(err)
	}
	if !hasWorker(b, "viewer") {
		t.Fatal("other replica did not take over after shutdown released the lease")
	}

	// Disabling on the replica without the connection stops it on the owner.
	if err := a.SetEnabled(ctx, "viewer", false); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(tvSyncLeaseRenewInterval + 3*time.Second)
	for hasWorker(b, "viewer") {
		if time.Now().After(deadline) {
			t.Fatal("owner kept its connection after the account was disabled elsewhere")
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func TestTVSendVideoReachesTheReplicaHoldingTheConnection(t *testing.T) {
	commands := make(chan url.Values, 10)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		commands <- r.PostForm
	}))
	t.Cleanup(server.Close)
	owner, requester, db := tvReplicas(t, server.URL, server.Client())
	ctx := context.Background()

	if ok, err := db.ClaimYouTubeTVSyncLease(ctx, "viewer", owner.replicaID, time.Minute); !ok || err != nil {
		t.Fatalf("claim: %v %v", ok, err)
	}
	connCtx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	connection := &tvSyncConnection{ctx: connCtx, cancel: cancel, session: &lounge.Session{ScreenID: "screen", SID: "sid", GSessionID: "gsid"}, runtime: newTVSyncRuntime(false, nil)}
	connection.runtime.screenOnline = true
	connection.runtime.lastEventAt = time.Now()
	owner.registerTVConnection("viewer", connection)
	loopCtx, stopLoop := context.WithCancel(context.Background())
	t.Cleanup(stopLoop)
	go owner.RunCommandLoop(loopCtx)

	// Before the owner publishes presence, the TV reads as offline elsewhere.
	if status, err := requester.PlayerStatus(ctx, "viewer"); err != nil || status.Online {
		t.Fatalf("status before presence = %+v, %v", status, err)
	}
	if ok, err := db.RenewYouTubeTVSyncLease(ctx, "viewer", owner.replicaID, time.Minute, true); !ok || err != nil {
		t.Fatalf("renew: %v %v", ok, err)
	}
	status, err := requester.PlayerStatus(ctx, "viewer")
	if err != nil || !status.Online || status.ScreenName != "Living Room" {
		t.Fatalf("status = %+v, %v", status, err)
	}

	if err := requester.SendVideo(ctx, "viewer", "abcdefghijk", 61); err != nil {
		t.Fatalf("remote send: %v", err)
	}
	select {
	case form := <-commands:
		if form.Get("req0__sc") != "setPlaylist" || form.Get("req0_videoId") != "abcdefghijk" || form.Get("req0_currentTime") != "61.000" {
			t.Fatalf("lounge command = %v", form)
		}
	default:
		t.Fatal("owner did not send the command to the TV")
	}

	// The owner answers for a receiver that went away since its last renewal.
	connection.eventsMu.Lock()
	connection.runtime.screenOnline = false
	connection.eventsMu.Unlock()
	if err := requester.SendVideo(ctx, "viewer", "abcdefghijk", 0); !errors.Is(err, ErrTVOffline) {
		t.Fatalf("send to offline receiver: %v", err)
	}

	// Without a live owner, nothing is queued.
	stopLoop()
	if err := db.ReleaseYouTubeTVSyncLease(ctx, "viewer", owner.replicaID); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	if err := requester.SendVideo(ctx, "viewer", "abcdefghijk", 0); !errors.Is(err, ErrTVOffline) || time.Since(started) > time.Second {
		t.Fatalf("send without owner: %v after %v", err, time.Since(started))
	}
	if len(commands) != 0 {
		t.Fatal("offline sends reached the TV")
	}
}

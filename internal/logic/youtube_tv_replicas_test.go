package logic

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aarondl/null/v9"
	"github.com/cufee/feedlr-yt/internal/api/youtube"
	"github.com/cufee/feedlr-yt/internal/api/youtube/lounge"
	"github.com/cufee/feedlr-yt/internal/database"
	"github.com/cufee/feedlr-yt/internal/database/dbtest"
	"github.com/cufee/feedlr-yt/internal/types"
	"github.com/matryer/is"
)

// tvReplicas returns two services sharing one database, as two replicas would.
func tvReplicas(t *testing.T, url, loungeURL string, client *http.Client) (a, b *YouTubeTVSyncService, db database.Client) {
	t.Helper()
	t.Setenv("YOUTUBE_SYNC_ENCRYPTION_SECRET", "secret")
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

func TestTVHistorySurvivesMetadataOutageAndReplicaShutdown(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/bc/bind" {
			t.Error("unexpected request outside Lounge")
			http.NotFound(w, r)
			return
		}
		chunk := `[[1,["c","sid"]],[2,["S","gsid"]],[3,["nowPlaying",{"videoId":"abc-DEF_123","state":"1","currentTime":"0.000"}]]]`
		if r.Method == http.MethodGet {
			chunk = `[[4,["onStateChange",{"state":"1","currentTime":"120.812"}]],[5,["onStateChange",{"state":"1","currentTime":"30.250"}]],[6,["onStateChange",{"state":"0","currentTime":"37.250"}]]]`
		}
		fmt.Fprintf(w, "%d\n%s\n", len(chunk)+1, chunk)
	}))
	defer server.Close()
	url := dbtest.URL(t)
	owner, reader, db := tvReplicas(t, url, server.URL, server.Client())
	ctx, is := t.Context(), is.New(t)
	conn, err := sql.Open("pgx", url)
	is.NoErr(err)
	defer conn.Close()
	account, err := db.GetYouTubeTVSyncAccountByUserID(ctx, "viewer")
	is.NoErr(err)
	account.LoungeTokenEnc, err = owner.crypto.Encrypt([]byte("fixture"), account.UserID)
	is.NoErr(err)
	account.EncSecretHash = owner.crypto.secretHash
	owner.metadata = newTVMetadataImporter(db, nil)
	var attempts atomic.Int32
	blocked := func(context.Context, string) (*youtube.VideoDetails, error) {
		attempts.Add(1)
		return nil, youtube.ErrLoginRequired
	}
	owner.metadata.fetchVideo = blocked
	is.NoErr(owner.connectAndRunOnce(ctx, account))
	owner.metadata.tasks.Wait()
	// The immediate claim can skip a row locked by the next progress tick.
	// Run the periodic drain after the terminal write has committed.
	owner.metadata.dispatch()
	owner.metadata.tasks.Wait()
	is.Equal(attempts.Load(), int32(1))
	owner.Shutdown()
	// No more Lounge events. Advance only the disposable database's retry clock.
	is.NoErr(db.SetYouTubeTVSyncAccountEnabled(ctx, "viewer", false))
	library := Library{DB: reader.db.(database.Client)}
	reader.metadata = newTVMetadataImporter(library.DB, nil)
	reader.metadata.fetchVideo = blocked
	tick := func() {
		is.NoErr(reader.RunConnectionTick(ctx))
		reader.metadata.tasks.Wait()
	}
	tick()
	is.Equal(attempts.Load(), int32(1)) // Backoff survives shutdown.
	for n := 1; n <= 3; n++ {
		var progress int
		is.NoErr(conn.QueryRowContext(ctx, `UPDATE pending_tv_progress SET retry_at=now() WHERE user_id='viewer' AND attempts=$1 RETURNING progress`, n).Scan(&progress))
		is.Equal(progress, 37)
		history, _, err := library.GetRecentVideosProps(ctx, "viewer", types.MediaSourceYouTube, 24, 0)
		is.NoErr(err)
		is.Equal(len(history), 1)
		is.Equal(history[0].ID, tvVideo)
		is.Equal(history[0].Progress, 37)
		is.Equal(history[0].Title, "")
		if n < 3 {
			tick()
		}
	}
	is.Equal(attempts.Load(), int32(3))
	reader.metadata.fetchVideo = func(_ context.Context, id string) (*youtube.VideoDetails, error) { return testTVVideo(id), nil }
	reader.metadata.fetchChannel = func(_ context.Context, id string) (*youtube.Channel, error) {
		return &youtube.Channel{ID: id, Title: "Sample channel", Thumbnail: "avatar"}, nil
	}
	tick()
	history, _, err := library.GetRecentVideosProps(ctx, "viewer", types.MediaSourceYouTube, 24, 0)
	is.NoErr(err)
	is.Equal(len(history), 1)
	is.Equal(history[0].ID, tvVideo)
	is.Equal(history[0].Progress, 37)
	is.Equal(history[0].Title, "Video title")
	is.Equal(history[0].Channel.Title, "Sample channel")
	is.Equal(history[0].Duration, 300)
}

func TestTVReconnectResumesPendingProgressBeforeMetadataRecovers(t *testing.T) {
	ctx, is := t.Context(), is.New(t)
	owner, next, db := tvReplicas(t, dbtest.URL(t), "http://127.0.0.1:1", &http.Client{})
	owner.metadata = newTVMetadataImporter(db, nil)
	started := make(chan struct{})
	owner.metadata.fetchVideo = func(ctx context.Context, _ string) (*youtube.VideoDetails, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	v := &tvSyncVideoRuntime{}
	v.observeProgress(1200)
	owner.writeTVProgress(ctx, "viewer", tvVideo, v, time.Now(), false)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("import did not start")
	}
	owner.Shutdown()
	is.Equal(owner.metadata.active, 0)
	h := newTVPlaybackHarness(t, 0)
	next.lounge = h.service.lounge
	next.metadata = newTVMetadataImporter(next.db.(database.Client), nil)
	next.metadata.fetchVideo = func(context.Context, string) (*youtube.VideoDetails, error) { return nil, youtube.ErrLoginRequired }
	h.service = next
	h.account.UserID = "viewer"
	h.account.LastVideoID = null.StringFrom(tvVideo)
	h.account.LastDisconnectAt = null.TimeFrom(time.Now())
	h.playing(1)
	h.playing(2)
	h.expectCommands("getNowPlaying", "seekTo 1200.000")
	progress, err := next.getStoredProgress(ctx, "viewer", tvVideo)
	is.NoErr(err)
	is.Equal(progress, 1200)
	h.playing(1201)
	h.playing(45)
	progress, err = next.getStoredProgress(ctx, "viewer", tvVideo)
	is.NoErr(err)
	is.Equal(progress, 45)
}

type testTVLease struct {
	database.ReplicaClient
	claiming chan struct{}
	released atomic.Bool
	renewals atomic.Int32
}

func (l *testTVLease) ClaimYouTubeTVSyncLease(ctx context.Context, _, _ string, _ time.Duration) (bool, error) {
	if l.claiming != nil {
		close(l.claiming)
		<-ctx.Done() // The claim committed just before shutdown.
	}
	return true, nil
}

func (l *testTVLease) RenewYouTubeTVSyncLease(context.Context, string, string, time.Duration, bool) (bool, error) {
	if l.renewals.Add(1) == 1 {
		return false, errors.New("temporary outage")
	}
	return false, nil // A different replica now holds the lease.
}

func (l *testTVLease) ReleaseYouTubeTVSyncLease(context.Context, string, string) error {
	l.released.Store(true)
	return nil
}

func leaseService(l *testTVLease) *YouTubeTVSyncService {
	account := &database.YouTubeTVSyncAccount{UserID: "viewer", SyncEnabled: true}
	return &YouTubeTVSyncService{
		db:       &tvSyncAccountListStore{youTubeTVSyncStore: &mockTVSyncStore{account: account}, accounts: []*database.YouTubeTVSyncAccount{account}},
		replicas: l, workers: map[string]*tvSyncWorker{}, crypto: newYouTubeSyncCrypto("secret"),
		reconnectMin: tvSyncReconnectMin, reconnectMax: tvSyncReconnectMax,
	}
}

func TestTVShutdownReleasesInFlightClaim(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lease := &testTVLease{claiming: make(chan struct{})}
		s := leaseService(lease)
		s.kickConnectionTick()
		<-lease.claiming
		s.Shutdown()
		is.New(t).True(lease.released.Load() && !hasWorker(s, "viewer"))
	})
}

func TestTVWorkerRetriesLeaseErrorButStopsOnTakeover(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		is := is.New(t)
		lease := &testTVLease{}
		s := leaseService(lease)
		defer s.Shutdown()
		is.NoErr(s.RunConnectionTick(t.Context()))
		time.Sleep(tvSyncLeaseRenewInterval)
		synctest.Wait()
		is.Equal(lease.renewals.Load(), int32(1))
		is.True(hasWorker(s, "viewer") && !lease.released.Load())
		time.Sleep(tvSyncLeaseRenewInterval)
		synctest.Wait()
		is.Equal(lease.renewals.Load(), int32(2))
		is.True(!hasWorker(s, "viewer") && lease.released.Load())
	})
}

func TestTVSyncAccountRunsOnOneReplicaAndMovesOnShutdownOrDisable(t *testing.T) {
	a, b, _ := tvReplicas(t, dbtest.URL(t), "http://127.0.0.1:1", &http.Client{})
	ctx := t.Context()
	is := is.New(t)

	// Connecting fails (the token cannot be decrypted), so the worker keeps the
	// lease while it waits to reconnect, like a TV that is temporarily off.
	is.NoErr(a.RunConnectionTick(ctx))
	is.NoErr(b.RunConnectionTick(ctx))
	is.True(hasWorker(a, "viewer") && !hasWorker(b, "viewer"))

	a.Shutdown()
	is.NoErr(a.RunConnectionTick(ctx))
	is.True(!hasWorker(a, "viewer"))
	is.NoErr(b.RunConnectionTick(ctx))
	b.workersMu.Lock()
	worker := b.workers["viewer"]
	b.workersMu.Unlock()
	is.True(worker != nil)

	// Disabling on the replica without the connection stops it on the owner.
	is.NoErr(a.SetEnabled(ctx, "viewer", false))
	is.NoErr(b.RunConnectionTick(ctx))
	select {
	case <-worker.done:
		is.True(!hasWorker(b, "viewer"))
	case <-time.After(5 * time.Second):
		t.Fatal("owner kept its connection after the account was disabled elsewhere")
	}
}

func TestTVSendVideoReachesTheReplicaHoldingTheConnection(t *testing.T) {
	commands := make(chan url.Values, 10)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		commands <- r.PostForm
	}))
	t.Cleanup(server.Close)
	owner, requester, db := tvReplicas(t, dbtest.URL(t), server.URL, server.Client())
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
	connection.runtime.mu.Lock()
	connection.runtime.screenOnline = false
	connection.runtime.mu.Unlock()
	if err := requester.SendVideo(ctx, "viewer", "abcdefghijk", 0); !errors.Is(err, ErrTVOffline) {
		t.Fatalf("send to offline receiver: %v", err)
	}

	// Without a live owner, nothing is queued.
	stopLoop()
	owner.Shutdown()
	if err := db.ReleaseYouTubeTVSyncLease(ctx, "viewer", owner.replicaID); err != nil {
		t.Fatal(err)
	}
	if err := requester.SendVideo(ctx, "viewer", "abcdefghijk", 0); !errors.Is(err, ErrTVOffline) {
		t.Fatalf("send without owner: %v", err)
	}
	if pending, err := db.ClaimYouTubeTVCommands(ctx, []string{"viewer"}, time.Minute); err != nil || len(pending) != 0 {
		t.Fatalf("queued after lease release: %v, %v", pending, err)
	}
	if len(commands) != 0 {
		t.Fatal("offline sends reached the TV")
	}
}

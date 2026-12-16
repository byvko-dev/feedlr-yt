package logic

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cufee/feedlr-yt/internal/api/sponsorblock"
	"github.com/cufee/feedlr-yt/internal/api/youtube/lounge"
	"github.com/cufee/feedlr-yt/internal/database"
	"github.com/cufee/feedlr-yt/internal/metrics"
	"github.com/matryer/is"
)

func TestTVSyncAndLoungeShareInjectedRecorder(t *testing.T) {
	t.Setenv("YOUTUBE_SYNC_ENCRYPTION_SECRET", "secret")
	recorder := metrics.New()
	s, err := NewYouTubeTVSyncService(nil, nil, nil, "replica", nil, recorder)
	is.New(t).NoErr(err)
	t.Cleanup(s.Shutdown)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err = s.lounge.Subscribe(ctx, &lounge.Session{SID: "sid", GSessionID: "gsid"}, nil)
	is.New(t).True(errors.Is(err, context.Canceled))
	s.recordDisconnect("viewer", tvSyncStateDisconnected, err)
	response := httptest.NewRecorder()
	recorder.Handler().ServeHTTP(response, httptest.NewRequest("GET", "/metrics", nil))
	for _, sample := range []string{
		`feedlr_youtube_tv_calls_total{operation="subscribe",outcome="error"} 1`,
		`feedlr_youtube_tv_sync_events_total{event="disconnect_disconnected",outcome="error"} 1`,
	} {
		if !strings.Contains(response.Body.String(), sample) {
			t.Errorf("missing metric %s", sample)
		}
	}
}

func TestNormalizeSponsorSegments(t *testing.T) {
	got := normalizeSponsorSegments([]sponsorblock.Segment{
		{Segment: []float64{35, 38}}, {Segment: []float64{19.5, 30}},
		{Segment: []float64{10, 20}}, {Segment: []float64{40, 40.5}},
		{Segment: []float64{9}}, {Segment: []float64{22, 15}},
	})
	is.New(t).Equal(got, []tvSyncSegment{{10, 30}, {35, 38}})
}

type tvSyncAccountListStore struct {
	youTubeTVSyncStore
	accounts []*database.YouTubeTVSyncAccount
}

func (s *tvSyncAccountListStore) ListEnabledYouTubeTVSyncAccounts(_ context.Context, limit int) ([]*database.YouTubeTVSyncAccount, error) {
	if limit > 0 && limit < len(s.accounts) {
		return s.accounts[:limit], nil
	}
	return s.accounts, nil
}

func TestConnectionTickPreservesWorkersBeyondFirstHundred(t *testing.T) {
	is := is.New(t)
	store := &tvSyncAccountListStore{}
	service := &YouTubeTVSyncService{db: store, workers: map[string]*tvSyncWorker{}}
	defer service.Shutdown()
	for i := range 105 {
		id := fmt.Sprintf("user-%03d", i)
		store.accounts = append(store.accounts, &database.YouTubeTVSyncAccount{UserID: id, SyncEnabled: true})
		worker := &tvSyncWorker{}
		worker.cancel = func() { service.unregisterWorker(id, worker) }
		service.workers[id] = worker
	}
	is.NoErr(service.RunConnectionTick(t.Context()))
	is.Equal(len(service.workers), 105)
	store.accounts = store.accounts[1:]
	store.accounts[0].ConnectionState = tvSyncStatePausedInactive
	is.NoErr(service.RunConnectionTick(t.Context()))
	is.Equal(len(service.workers), 103)
	is.True(!hasWorker(service, "user-000") && !hasWorker(service, "user-001"))
}

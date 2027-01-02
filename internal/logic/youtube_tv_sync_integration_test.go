package logic

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cufee/feedlr-yt/internal/api/youtube/lounge"
	"github.com/cufee/feedlr-yt/internal/database"
	"github.com/cufee/feedlr-yt/internal/database/models"
	"github.com/matryer/is"
)

type mockTVSyncStore struct {
	youTubeTVSyncStore
	mu      sync.Mutex
	account *database.YouTubeTVSyncAccount
	readErr error
	prefs   string // Saved settings JSON; empty disables SponsorBlock.
}

func (m *mockTVSyncStore) GetYouTubeTVSyncAccountByUserID(_ context.Context, userID string) (*database.YouTubeTVSyncAccount, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.readErr != nil {
		return nil, m.readErr
	}
	if m.account == nil || m.account.UserID != userID {
		return nil, sql.ErrNoRows
	}
	cp := *m.account
	return &cp, nil
}

func (m *mockTVSyncStore) UpdateYouTubeTVSyncLoungeToken(_ context.Context, userID, screenID, name string, token []byte, hash string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.account.UserID != userID || m.account.ScreenID != screenID {
		return sql.ErrNoRows
	}
	m.account.ScreenName, m.account.LoungeTokenEnc, m.account.EncSecretHash = name, token, hash
	return nil
}

func (m *mockTVSyncStore) UpdateYouTubeTVSyncState(_ context.Context, userID string, update database.YouTubeTVSyncStateUpdate) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.account == nil || m.account.UserID != userID {
		return sql.ErrNoRows
	}
	m.account.ConnectionState = update.ConnectionState
	m.account.LastError = update.LastError
	if update.LastDisconnectAt.Valid {
		m.account.LastDisconnectAt = update.LastDisconnectAt
	}
	if update.LastVideoID.Valid {
		m.account.LastVideoID = update.LastVideoID
	}
	return nil
}

func (m *mockTVSyncStore) GetUserSettings(_ context.Context, userID string) (*models.Setting, error) {
	return &models.Setting{UserID: userID, Data: []byte(cmp.Or(m.prefs, `{}`))}, nil
}

func newTVSession(t *testing.T, client *http.Client, url string) (*YouTubeTVSyncService, *tvMetadataTestStore) {
	t.Helper()
	crypto := newYouTubeSyncCrypto("secret")
	token, err := crypto.Encrypt([]byte("original"), "user")
	is.New(t).NoErr(err)
	store := newTVMetadataTestStore()
	store.account = &database.YouTubeTVSyncAccount{
		UserID: "user", ScreenID: "screen", ScreenName: "Living Room", SyncEnabled: true,
		LoungeTokenEnc: token, EncSecretHash: crypto.secretHash,
	}
	s := &YouTubeTVSyncService{db: store, crypto: crypto, metrics: &tvSyncMetrics{},
		lounge: lounge.NewClientWithBaseURL(client, url, nil), noEventTimeout: tvSyncNoEventTimeout}
	return s, store
}

func TestTVRefreshAndNoEventPause(t *testing.T) {
	const fresh = `{"screens":[{"screenId":"screen","loungeToken":"fresh"}]}`
	readErr := errors.New("account reload failed")
	for _, tc := range []struct {
		name, response                  string
		reload                          error
		wantError, wantToken, wantState string
	}{
		{"empty screens", `{"screens":[]}`, nil, "no screens", "original", tvSyncStateError},
		{"reload failed", fresh, readErr, readErr.Error(), "fresh", tvSyncStateError},
		{"reconnect", fresh, nil, "no events", "fresh", tvSyncStatePausedNoEvents},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				is := is.New(t)
				var binds []string
				handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch {
					case r.URL.Path == "/pairing/get_lounge_token_batch":
						is.Equal(r.FormValue("screen_ids"), "screen")
						fmt.Fprint(w, tc.response)
					case r.Method == http.MethodGet:
						<-r.Context().Done()
					default:
						token := r.FormValue("loungeIdToken")
						binds = append(binds, token)
						if token == "original" {
							w.WriteHeader(http.StatusUnauthorized)
							return
						}
						chunk := `[[1,["c","sid"]],[2,["S","gsid"]]]`
						fmt.Fprintf(w, "%d\n%s\n", len(chunk)+1, chunk)
					}
				})
				s, db := newTVSession(t, &http.Client{Transport: youtubeTransport{handler}}, "https://tv.invalid")
				account := *db.account
				db.readErr = tc.reload
				ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
				defer cancel()
				start := time.Now()
				err := s.connectAndRunOnce(ctx, &account)
				if err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("connect error = %v, want %q", err, tc.wantError)
				}
				is.True(db.account.LastDisconnectAt.Valid)
				is.Equal(db.account.ConnectionState, tc.wantState)
				token, decryptErr := s.DecryptLoungeToken(db.account)
				is.NoErr(decryptErr)
				is.Equal(string(token), tc.wantToken)
				is.Equal(db.account.ScreenName, "Living Room")
				if tc.wantState == tvSyncStatePausedNoEvents {
					is.Equal(binds, []string{"original", "fresh"})
					is.Equal(s.metrics.connects.Load(), uint64(1))
					is.Equal(s.metrics.disconnects.Load(), uint64(1))
					idle := db.account.LastDisconnectAt.Time.Sub(start)
					is.True(idle >= time.Minute && idle <= 65*time.Second)
				} else {
					is.Equal(binds, []string{"original"})
					is.True(strings.Contains(db.account.LastError, tc.wantError))
				}
			})
		})
	}
}

func TestTVPresenceFromInitialBindAndDisconnect(t *testing.T) {
	is := is.New(t)
	subscribed := make(chan string, 1)
	disconnect := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			chunk := `[[1,["c","sid"]],[2,["S","gsid"]],[3,["loungeStatus",{"devices":"[{\"type\":\"LOUNGE_SCREEN\"}]"}]],[4,["nowPlaying",{"videoId":"video","currentTime":"1200","state":"1"}]]]`
			fmt.Fprintf(w, "%d\n%s\n", len(chunk)+1, chunk)
			return
		}
		subscribed <- r.URL.Query().Get("AID")
		select {
		case <-r.Context().Done():
		case <-disconnect:
			chunk := `[[5,["loungeScreenDisconnected"]]]`
			fmt.Fprintf(w, "%d\n%s\n", len(chunk)+1, chunk)
		}
	}))
	defer server.Close()
	s, db := newTVSession(t, server.Client(), server.URL)
	db.videos["video"] = &models.Video{ID: "video"}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	account := *db.account
	go func() { done <- s.connectAndRunOnce(ctx, &account) }()
	select {
	case aid := <-subscribed:
		is.Equal(aid, "4")
	case err := <-done:
		t.Fatalf("subscription ended before initial playback: %v", err)
	}
	status, err := s.PlayerStatus(ctx, "user")
	is.NoErr(err)
	is.Equal(status, TVPlayerStatus{Online: true, ScreenName: "Living Room"})
	updated, err := db.GetYouTubeTVSyncAccountByUserID(ctx, "user")
	is.NoErr(err)
	is.Equal(updated.LastVideoID.String, "video")
	views, err := db.GetUserViews(ctx, "user", "video")
	is.NoErr(err)
	is.Equal(len(views), 1)
	is.Equal(views[0].Progress, int64(1200))
	close(disconnect)
	err = <-done
	is.True(err != nil && strings.Contains(err.Error(), "screen disconnected"))
	status, err = s.PlayerStatus(ctx, "user")
	is.NoErr(err)
	is.Equal(status, TVPlayerStatus{})
}

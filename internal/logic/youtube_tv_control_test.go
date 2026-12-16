package logic

import (
	"context"
	"errors"
	"math"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cufee/feedlr-yt/internal/api/youtube/lounge"
	"github.com/matryer/is"
)

func TestTVPlayerAvailability(t *testing.T) {
	for name, change := range map[string]func(*tvPlaybackHarness){
		"cloud session alone":      func(h *tvPlaybackHarness) { h.runtime.screenOnline = false },
		"stale events":             func(h *tvPlaybackHarness) { h.runtime.lastEventAt = time.Now().Add(-2 * time.Minute) },
		"canceled stream":          func(h *tvPlaybackHarness) { h.cancel() },
		"disabled":                 func(h *tvPlaybackHarness) { h.store.account.SyncEnabled = false },
		"unpaired":                 func(h *tvPlaybackHarness) { h.store.account = nil },
		"paired to another screen": func(h *tvPlaybackHarness) { h.store.account.ScreenID = "other" },
		"no live worker":           func(h *tvPlaybackHarness) { h.service.removeTVConnection("user", h.tvSyncConnection) },
	} {
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			h := newTVPlaybackHarness(t, 0)
			change(h)
			status, err := h.service.PlayerStatus(t.Context(), "user")
			is.NoErr(err)
			is.Equal(status, TVPlayerStatus{})
			is.True(errors.Is(h.service.SendVideo(t.Context(), "user", tvVideo, 12), ErrTVOffline))
			h.expectCommands()
		})
	}
}

func TestTVSendUsesUserSessionAndPosition(t *testing.T) {
	is := is.New(t)
	h := newTVPlaybackHarness(t, 900)
	s, ctx := h.service, t.Context()
	status, err := s.PlayerStatus(ctx, "someone-else")
	is.NoErr(err)
	is.Equal(status, TVPlayerStatus{})
	is.True(errors.Is(s.SendVideo(ctx, "someone-else", tvVideo, 12), ErrTVOffline))
	for _, position := range []float64{-1, math.NaN(), math.Inf(1), math.MaxInt32 + 1} {
		if err := s.SendVideo(ctx, "user", tvVideo, position); !errors.Is(err, ErrInvalidTVVideo) {
			t.Fatalf("position %v: %v", position, err)
		}
	}
	for _, id := range []string{"pe_podcast-episode", "abc/DEF_123", ""} {
		is.True(errors.Is(s.SendVideo(ctx, "user", id, 0), ErrInvalidTVVideo))
	}
	h.expectCommands()
	is.NoErr(s.SendVideo(ctx, "user", tvVideo, 12.5))
	h.playing(12)
	h.expectProgress(12)
	h.expectCommands("setPlaylist")
	is.Equal(h.commands[0].Get("req0_videoId"), tvVideo)
	is.Equal(h.commands[0].Get("req0_currentTime"), "12.500")
}

func TestTVHandoffSurvivesPreviousPlaybackTeardown(t *testing.T) {
	h := newTVPlaybackHarness(t, 900)
	is.New(t).NoErr(h.service.SendVideo(t.Context(), "user", tvVideo, 0))
	h.event("nowPlaying", map[string]any{"videoId": tvVideo})
	h.event("onStateChange", map[string]any{"videoId": tvVideo, "currentTime": 0, "state": "0"})
	h.playing(0)
	h.playing(1)
	h.expectProgress(1)
	h.expectCommands("setPlaylist", "getNowPlaying")
}

func TestTVSendExpiredSessionRemovesPresence(t *testing.T) {
	is := is.New(t)
	h := newTVPlaybackHarness(t, 0)
	h.commandStatus = http.StatusUnauthorized
	is.True(errors.Is(h.service.SendVideo(t.Context(), "user", tvVideo, 12), lounge.ErrAuthExpired))
	status, err := h.service.PlayerStatus(t.Context(), "user")
	is.NoErr(err)
	is.Equal(status, TVPlayerStatus{})
	is.True(h.runtime.handoff == nil && h.ctx.Err() != nil)
}

func TestTVConnectionCleanupPreservesReplacement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		is := is.New(t)
		h := newTVPlaybackHarness(t, 0)
		started := make(chan struct{})
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("SID") == "sid" {
				close(started)
				<-r.Context().Done()
				w.WriteHeader(http.StatusUnauthorized)
			}
		})
		s := h.service
		s.lounge = lounge.NewClient(&http.Client{Transport: youtubeTransport{handler}}, nil)
		done := make(chan error, 1)
		go func() { done <- s.SendVideo(t.Context(), "user", tvVideo, 12) }()
		<-started
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		replacement := &tvSyncConnection{ctx: ctx, cancel: cancel, session: &lounge.Session{ScreenID: "screen", SID: "new", GSessionID: "gsid"}, runtime: newTVSyncRuntime(false, nil)}
		replacement.runtime.screenOnline = true
		s.registerTVConnection("user", replacement)
		is.True(errors.Is(h.ctx.Err(), context.Canceled))
		if err := <-done; !errors.Is(err, lounge.ErrAuthExpired) {
			t.Fatalf("late 401 on replaced session: %v", err)
		}
		s.removeTVConnection("user", h.tvSyncConnection)
		status, err := s.PlayerStatus(t.Context(), "user")
		is.NoErr(err)
		is.Equal(status, TVPlayerStatus{Online: true, ScreenName: "Living Room"})
		is.NoErr(s.SendVideo(t.Context(), "user", tvVideo, 42))
		is.True(h.runtime.handoff == nil && replacement.runtime.handoff != nil)
		is.Equal(replacement.runtime.handoff.position, 42)
	})
}

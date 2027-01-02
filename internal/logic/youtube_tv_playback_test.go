package logic

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aarondl/null/v9"
	"github.com/cufee/feedlr-yt/internal/api/sponsorblock"
	"github.com/cufee/feedlr-yt/internal/api/youtube/lounge"
	"github.com/cufee/feedlr-yt/internal/database"
	"github.com/cufee/feedlr-yt/internal/database/models"
	"github.com/matryer/is"
)

const tvVideo = "abc-DEF_123"

type tvPlaybackHarness struct {
	*tvSyncConnection
	t             *testing.T
	store         *tvMetadataTestStore
	service       *YouTubeTVSyncService
	account       *database.YouTubeTVSyncAccount
	commands      []url.Values
	commandStatus int
}

func newTVPlaybackHarness(t *testing.T, saved int64) *tvPlaybackHarness {
	t.Helper()
	h := &tvPlaybackHarness{t: t, commandStatus: http.StatusOK}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		is.New(t).NoErr(r.ParseForm())
		h.commands = append(h.commands, r.PostForm)
		w.WriteHeader(h.commandStatus)
	})
	h.service, h.store = newTVSession(t, &http.Client{Transport: youtubeTransport{handler}}, "https://tv.invalid")
	h.store.account.ConnectionState = tvSyncStateConnected
	account := *h.store.account // The worker holds a snapshot, not a live database row.
	h.account = &account
	h.store.videos[tvVideo] = &models.Video{ID: tvVideo}
	h.store.views["user:"+tvVideo] = &models.View{UserID: "user", VideoID: tvVideo, Progress: saved}
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	h.tvSyncConnection = &tvSyncConnection{ctx: ctx, cancel: cancel, session: &lounge.Session{ScreenID: "screen", SID: "sid", GSessionID: "gsid"}, runtime: newTVSyncRuntime()}
	h.runtime.screenOnline = true
	h.service.registerTVConnection("user", h.tvSyncConnection)
	return h
}

func (h *tvPlaybackHarness) event(kind string, fields map[string]any) {
	h.t.Helper()
	err := h.service.processEvent(h.ctx, h.account, h.session, h.runtime, lounge.Event{Type: kind, Args: []any{fields}})
	if err != nil {
		h.t.Fatal(err)
	}
}

func (h *tvPlaybackHarness) playing(second int) {
	h.t.Helper()
	h.event("nowPlaying", map[string]any{"videoId": tvVideo, "currentTime": second, "state": "1"})
}

func (h *tvPlaybackHarness) expectProgress(want int64) {
	h.t.Helper()
	if got := h.store.views["user:"+tvVideo]; got == nil || got.Progress != want {
		h.t.Fatalf("saved view = %+v, want progress %d", got, want)
	}
}

func (h *tvPlaybackHarness) expectCommands(want ...string) {
	h.t.Helper()
	var got []string
	for _, form := range h.commands {
		command := form.Get("req0__sc")
		if command == "seekTo" {
			command += " " + form.Get("req0_newTime")
		}
		got = append(got, command)
	}
	if !slices.Equal(got, want) {
		h.t.Fatalf("commands %q, want %q", got, want)
	}
}

func TestTVPlaybackSponsorSkipsAndProgressThrottle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		is := is.New(t)
		h := newTVPlaybackHarness(t, 0)
		h.store.prefs = `{"SponsorBlock":{"SponsorBlockEnabled":true,"SelectedSponsorBlockCategories":["sponsor"]}}`
		loads := 0
		h.service.sponsor = sponsorblock.NewClient("https://sb.invalid", youtubeTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			loads++
			is.Equal(r.URL.Query().Get("videoID"), tvVideo)
			is.Equal(r.URL.Query()["category"], []string{"sponsor"})
			if loads > 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.Write([]byte(`[{"segment":[35,38]},{"segment":[19.5,30]},{"segment":[10,20]}]`))
		})})
		h.playing(5)
		h.expectProgress(5)
		h.commandStatus = http.StatusInternalServerError
		h.playing(10)
		h.commandStatus = http.StatusOK
		h.playing(11) // Retry the failed seek to the end of the merged segment.
		h.playing(35) // A second skip must wait for the cooldown.
		h.expectCommands("seekTo 30.000", "seekTo 30.000")
		time.Sleep(9 * time.Second)
		h.playing(12) // Rewinding into a skipped segment must not loop.
		h.playing(36)
		h.expectCommands("seekTo 30.000", "seekTo 30.000", "seekTo 38.000")
		h.expectProgress(5)
		time.Sleep(time.Second)
		h.playing(39)
		h.expectProgress(39)
		is.Equal(loads, 1)
		h.event("nowPlaying", map[string]any{"videoId": ""})
		h.playing(45) // A fresh playback still saves progress during an outage.
		is.Equal(loads, 2)
		h.expectProgress(45)
	})
}

func TestTVPlaybackSkipPreferencesApplyDuringPlayback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newTVPlaybackHarness(t, 0)
		segments := map[string]string{"sponsor": `[{"segment":[10,20]}]`, "intro": `[{"segment":[40,50]}]`}
		h.service.sponsor = sponsorblock.NewClient("https://sb.invalid", youtubeTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(segments[r.URL.Query().Get("category")]))
		})})
		prefs := func(category string, tvSkipDisabled bool) {
			h.store.prefs = fmt.Sprintf(`{"SponsorBlock":{"SponsorBlockEnabled":true,"SelectedSponsorBlockCategories":[%q],"TVSkipDisabled":%t}}`, category, tvSkipDisabled)
		}
		prefs("sponsor", true)
		h.playing(12)
		h.expectCommands()
		h.expectProgress(12) // Progress still syncs while the TV does its own skipping.
		prefs("sponsor", false)
		h.playing(13)
		h.expectCommands("seekTo 20.000")
		time.Sleep(2 * time.Second)
		prefs("intro", false)
		h.playing(42)
		h.expectCommands("seekTo 20.000", "seekTo 50.000")
	})
}

func TestTVPlaybackWaitsForCompletePlayingSnapshot(t *testing.T) {
	h := newTVPlaybackHarness(t, 1200)
	for _, state := range []string{"-1", "1081", "2", "0"} {
		h.event("nowPlaying", map[string]any{"videoId": tvVideo, "state": state, "currentTime": 5})
		h.event("onStateChange", map[string]any{"currentTime": 6})
		h.expectProgress(1200)
		h.expectCommands()
	}
	is.New(t).Equal(h.runtime.currentVideo(), "")
	h.event("onStateChange", map[string]any{"videoId": tvVideo, "state": "1"})
	h.expectCommands("getNowPlaying")
	h.playing(0)
	h.expectCommands("getNowPlaying", "seekTo 1200.000")
	h.expectProgress(1200)
}

func TestTVPlaybackJoinsMidVideoWithoutGuessingIdentity(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newTVPlaybackHarness(t, 0)
		h.account.LastVideoID = null.StringFrom(tvVideo)
		h.event("onStateChange", map[string]any{"state": "2", "currentTime": 99})
		h.expectCommands()
		h.commandStatus = http.StatusServiceUnavailable // A failed poll must not end the subscription.
		for _, second := range []int{100, 110, 120} {
			h.event("onStateChange", map[string]any{"state": "1", "currentTime": second})
			h.commandStatus = http.StatusOK
			time.Sleep(10 * time.Second)
		}
		h.expectCommands("getNowPlaying", "getNowPlaying")
		h.expectProgress(0)
		h.playing(131)
		h.expectProgress(131)
	})
}

func TestTVPlaybackConfirmedResumeAllowsRewindAndRestart(t *testing.T) {
	h := newTVPlaybackHarness(t, 1200)
	h.playing(0)
	h.playing(0)
	h.playing(3) // HTTP success alone does not confirm a seek.
	h.expectProgress(1200)
	h.playing(1201)
	h.expectProgress(1201)
	h.playing(30)
	h.event("onStateChange", map[string]any{"state": "2"})
	h.expectProgress(30)
	h.playing(0)
	h.expectProgress(30)
	h.playing(1)
	h.event("onStateChange", map[string]any{"state": "2", "currentTime": 2})
	h.expectProgress(2)
	h.expectCommands("seekTo 1200.000")
}

func TestTVPlaybackReconnectWaitsForAdvanceThenResumes(t *testing.T) {
	h := newTVPlaybackHarness(t, 1200)
	h.account.LastVideoID = null.StringFrom(tvVideo)
	h.account.LastDisconnectAt = null.TimeFrom(time.Now())
	for range 3 {
		h.playing(0)
	}
	h.expectCommands("getNowPlaying")
	h.playing(1)
	h.expectProgress(1200)
	h.expectCommands("getNowPlaying", "seekTo 1200.000")
	h.event("onStateChange", map[string]any{"currentTime": 1202, "state": "2"})
	h.expectProgress(1202)
}

func TestTVPlaybackResumeWindow(t *testing.T) {
	for _, tc := range []struct {
		name, previous string
		age            time.Duration
		second         int
		seek           bool
	}{
		{"different video", "other", time.Second, 10, true},
		{"old disconnect", tvVideo, 3 * time.Minute, 90, true},
		{"already playing", tvVideo, time.Second, 91, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newTVPlaybackHarness(t, 1200)
			h.account.LastVideoID = null.StringFrom(tc.previous)
			h.account.LastDisconnectAt = null.TimeFrom(time.Now().Add(-tc.age))
			h.playing(tc.second)
			if tc.seek {
				h.expectCommands("seekTo 1200.000")
				h.expectProgress(1200)
			} else {
				h.expectCommands()
				h.expectProgress(int64(tc.second))
			}
		})
	}
}

func TestTVPlaybackResumeRetriesAreBoundedAndRecover(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newTVPlaybackHarness(t, 1200)
		h.commandStatus = http.StatusInternalServerError
		h.playing(0)
		for second := 1; second <= 30; second++ {
			time.Sleep(time.Second)
			h.playing(0)
			h.expectProgress(1200)
			if got, want := len(h.commands), min(3, 1+second/5); got != want {
				t.Fatalf("at %ds got %d resume attempts, want %d", second, got, want)
			}
		}
		h.expectCommands("seekTo 1200.000", "seekTo 1200.000", "seekTo 1200.000")
		h.playing(5) // After timeout only advancing playback can override the target.
		h.expectProgress(5)
	})
}

func TestTVPlaybackFlushesOnVideoChangeAndDisconnect(t *testing.T) {
	for _, ending := range []string{"empty", "new", "disconnect", "ended-zero", "completed"} {
		t.Run(ending, func(t *testing.T) {
			h := newTVPlaybackHarness(t, 1200)
			h.playing(1200)
			h.event("onStateChange", map[string]any{"currentTime": 1205})
			h.expectProgress(1200)
			var video, state string
			want := int64(1205)
			switch ending {
			case "empty":
				h.event("nowPlaying", map[string]any{})
			case "new":
				video, state = "another-video", "-1"
				h.event("nowPlaying", map[string]any{"videoId": video, "state": state})
			case "ended-zero":
				h.event("onStateChange", map[string]any{"currentTime": 0, "state": "0"})
			case "completed":
				want = 1210
				h.event("onStateChange", map[string]any{"currentTime": 1212.9, "duration": 1210, "state": "0"})
			case "disconnect":
				err := h.service.processEvent(h.ctx, h.account, h.session, h.runtime, lounge.Event{Type: "loungeScreenDisconnected"})
				is.New(t).True(err != nil)
			}
			h.expectProgress(want)
			id, current := h.runtime.currentPlaybackSnapshot()
			if id != video || current != state || h.runtime.resumeAppliedForCurrentVideo() {
				t.Fatalf("%s retained playback: video=%q state=%q resume=%t", ending, id, current, h.runtime.resumeAppliedForCurrentVideo())
			}
		})
	}
}

func TestTVPlaybackSameVideoResumesAfterHoursIdle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newTVPlaybackHarness(t, 1200)
		h.playing(1200)
		h.playing(0)
		time.Sleep(3 * time.Hour)
		h.event("noop", nil)
		h.event("onStateChange", map[string]any{"currentTime": 20})
		h.playing(0)
		is.New(t).True(!h.runtime.playbackFresh(time.Now()))
		h.expectCommands()
		h.expectProgress(1200)
		h.playing(1)
		h.expectCommands("getNowPlaying")
		h.playing(2)
		h.expectCommands("getNowPlaying", "seekTo 1200.000")
		h.expectProgress(1200)
		h.playing(1201)
		h.expectProgress(1201)
	})
}

func TestTVPlaybackUnchangedPausedSnapshotDoesNotOverwriteWebProgress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newTVPlaybackHarness(t, 1200)
		h.playing(1200)
		h.event("onStateChange", map[string]any{"currentTime": 1200, "state": "2"})
		webProgress := 1500
		_, err := h.store.PatchViewState(t.Context(), "user", tvVideo, database.ViewStatePatch{Progress: &webProgress})
		is.New(t).NoErr(err)
		time.Sleep(20 * time.Second)
		h.event("nowPlaying", map[string]any{"videoId": tvVideo, "currentTime": 1200, "state": "2"})
		h.expectProgress(1500)
	})
}

type tvPlaybackViewReadFailure struct{ *tvMetadataTestStore }

func (s *tvPlaybackViewReadFailure) GetUserViews(context.Context, string, ...string) ([]*models.View, error) {
	return nil, errors.New("read unavailable")
}

func TestTVPlaybackResumeReadFailurePreservesProgressAndRetries(t *testing.T) {
	h := newTVPlaybackHarness(t, 1200)
	h.service.db = &tvPlaybackViewReadFailure{h.store}
	h.playing(5)
	h.expectProgress(1200)
	h.expectCommands()
	h.service.db = h.store
	h.playing(6)
	h.expectCommands("seekTo 1200.000")
	h.playing(1201)
	h.expectProgress(1201)
}

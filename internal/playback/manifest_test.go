package playback

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestLiveReloadAndAudioIsolation(t *testing.T) {
	f := newFake(t)
	s := newService(t, f)
	if !s.healthy(t.Context()) {
		t.Fatal("probe failed")
	}
	id := resolvedSession(t, s)
	master, err := s.Manifest("user", id)
	if err != nil || !strings.Contains(string(master), `URI="media/0.m3u8"`) || !strings.Contains(string(master), "FRAME-RATE=60") {
		t.Fatalf("master: %v %s", err, master)
	}
	segment := childSegment(t, s, id, "1.m3u8")
	before := f.sequence.Load()
	childSegment(t, s, id, "1.m3u8")
	if f.sequence.Load() != before+1 {
		t.Fatal("served stale live playlist")
	}
	audio := s.ResolveAudio(t.Context(), "user", "dQw4w9WgXcQ")
	if !audio.IsLive || !audio.AudioOnly || len(audio.Qualities) != 1 || audio.Qualities[0] != (Quality{3840, 2160}) {
		t.Fatalf("audio result: %+v", audio)
	}
	aid := strings.Split(audio.ManifestURL, "/")[3]
	for _, ref := range []string{segment, "1.m3u8", "0", "https://" + testHost + "/videoplayback"} {
		if _, err := s.OpenMedia(t.Context(), "user", aid, ref, "GET", ""); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unexpected audio access: %v", err)
		}
	}
	token := childSegment(t, s, aid, "0.m3u8")
	r, err := s.OpenMedia(t.Context(), "user", aid, token, "GET", "")
	if err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
	if r.Header.Get("Content-Type") != "audio/mp4" {
		t.Fatal("audio session streamed video")
	}
	f.redirect.Store(true)
	r, err = s.OpenMedia(t.Context(), "user", id, segment, "GET", "")
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	if r.StatusCode != http.StatusBadGateway || r.Header.Get("Location") != "" {
		t.Fatal("forwarded media redirect")
	}
}

func TestAudioOnlyPrefersOriginalUnlessViewerChoseDub(t *testing.T) {
	base, _ := url.Parse("https://" + testHost + "/master")
	const master = `#EXTM3U
#EXT-X-MEDIA:URI="en-low",TYPE=AUDIO,GROUP-ID="233",LANGUAGE="en",NAME="English - original",DEFAULT=NO
#EXT-X-MEDIA:URI="ar",TYPE=AUDIO,GROUP-ID="234",LANGUAGE="ar",NAME="العربية - dubbed",DEFAULT=YES
#EXT-X-MEDIA:URI="en",TYPE=AUDIO,GROUP-ID="234",LANGUAGE="en",NAME="English - original",DEFAULT=NO
#EXT-X-MEDIA:URI="es",TYPE=AUDIO,GROUP-ID="234",LANGUAGE="es",NAME="Español - dubbed",DEFAULT=NO
#EXT-X-STREAM-INF:BANDWIDTH=100000,AUDIO="234"
video
`
	var r resolved
	if err := r.parseMaster(base, strings.NewReader(master)); err != nil {
		t.Fatal(err)
	}
	for track, want := range map[AudioTrack]string{
		{}:                    "en",
		{Language: "missing"}: "en",
		{Language: "ar", Name: "العربية - dubbed"}: "ar",
		{Language: "es"}: "es",
	} {
		var result Result
		_, res, err := r.manifest(&track, &result)
		tracks := []AudioTrack{{"en", "English - original"}, {"ar", "العربية - dubbed"}, {"es", "Español - dubbed"}}
		if !slices.Equal(result.AudioTracks, tracks) || result.SelectedAudio == nil || result.SelectedAudio.Language != want || !slices.Contains(tracks, *result.SelectedAudio) {
			t.Fatalf("track metadata: %+v, %+v", result.AudioTracks, result.SelectedAudio)
		}
		if err != nil || len(res.Targets) != 1 || res.Targets["0.m3u8"] != "https://"+testHost+"/"+want {
			t.Fatalf("%+v: %v, %v", track, res.Targets, err)
		}
	}
	if len(r.Targets) != 5 || !strings.Contains(string(r.Master), `NAME="العربية - dubbed"`) {
		t.Fatal("audio session changed full master")
	}
}

func TestPlaylistRejectsUnsafeReferences(t *testing.T) {
	base, _ := url.Parse("https://" + testHost + "/master")
	for _, ref := range []string{"http://" + testHost + "/x", "//127.0.0.1/x", "//googlevideo.com.attacker.test/x", "//" + testHost + ":8443/x", "//user@" + testHost + "/x", "https://www.youtube.com/watch", "data:text/plain,foo"} {
		var r resolved
		input := `#EXTM3U
#EXT-X-MEDIA:TYPE=AUDIO,URI="` + ref + `"
#EXT-X-STREAM-INF:BANDWIDTH=100000
video
`
		if r.parseMaster(base, strings.NewReader(input)) == nil {
			t.Fatalf("accepted %q", ref)
		}
	}
}

func TestLongPlaylistSurvivesFailoverWithoutGrowingSession(t *testing.T) {
	f := newFake(t)
	store := &memoryStore{sessions: map[string][4]any{}}
	origin := newService(t, f)
	origin.config.Store = store
	id := resolvedSession(t, origin)
	// 10 hours at 5s with full-length signed URLs. A child must never go
	// into the shared store, even when another replica serves its last segment.
	const count = 7200
	segment := mediaFixtureURL(time.Now().Add(time.Hour).Unix(), "video/mp4", "v") + "&sig=" + strings.Repeat("x", 1200)
	input := "#EXTM3U\n" + strings.Repeat("#EXTINF:5,\n"+segment+"\n", count) + "#EXT-X-ENDLIST\n"
	replica, err := New(Config{Store: store, HTTPClient: &http.Client{Transport: playlistTransport(input)}})
	if err != nil {
		t.Fatal(err)
	}
	defer replica.Close()
	r, err := replica.OpenMedia(t.Context(), "user", id, "1.m3u8", "GET", "")
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	var last string
	var n int
	scan := bufio.NewScanner(r.Body)
	for scan.Scan() {
		if strings.HasPrefix(scan.Text(), "s") {
			n++
			last = scan.Text()
		}
	}
	if n != count || scan.Err() != nil {
		t.Fatalf("got %d segments: %v", n, scan.Err())
	}
	if len(store.sessions) != 1 || len(store.sessions[id][2].([]byte)) > 4096 {
		t.Fatal("persisted segments")
	}
	response, err := origin.OpenMedia(t.Context(), "user", id, last, "GET", "bytes=0-99")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != 206 {
		t.Fatal(response.StatusCode)
	}
}

func TestOverlappingLiveWindowsKeepSequencePathsAcrossReplicas(t *testing.T) {
	f := newFake(t)
	store := &memoryStore{sessions: map[string][4]any{}}
	origin := newService(t, f)
	origin.config.Store = store
	id := resolvedSession(t, origin)
	window := func(first int) []string {
		input := fmt.Sprintf(`#EXTM3U
#EXT-X-TARGETDURATION:5
#EXT-X-SERVER-CONTROL:CAN-BLOCK-RELOAD=YES,CAN-SKIP-UNTIL=60
#EXT-X-MEDIA-SEQUENCE:%d
#EXT-X-DISCONTINUITY-SEQUENCE:692
#EXT-X-PROGRAM-DATE-TIME:2026-12-14T22:21:45.052+00:00
#EXT-X-PART-INF:PART-TARGET=1
`, first)
		for n := first; n < first+3; n++ {
			if n == 3119485 {
				input += "#EXT-X-DISCONTINUITY\n"
			}
			input += fmt.Sprintf("#EXTINF:5,\n/videoplayback?mime=video/mp4&sn=%d&window=%d\n", n, first)
		}
		input += `#EXT-X-PART:DURATION=1,URI="part"
#EXT-X-PRELOAD-HINT:TYPE=PART,URI="hint"
#EXT-X-RENDITION-REPORT:URI="other",LAST-MSN=12
`
		replica, err := New(Config{Store: store, HTTPClient: &http.Client{Transport: playlistTransport(input)}})
		if err != nil {
			t.Fatal(err)
		}
		defer replica.Close()
		resp, err := replica.OpenMedia(t.Context(), "user", id, "1.m3u8", "GET", "")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		if err != nil || int64(len(data)) != resp.ContentLength {
			t.Fatal("incomplete playlist")
		}
		var refs []string
		for line := range strings.Lines(string(data)) {
			if strings.HasPrefix(line, "s") {
				refs = append(refs, strings.TrimSpace(line))
			}
			for _, removed := range []string{"SERVER-CONTROL", "PART", "PRELOAD-HINT", "RENDITION-REPORT"} {
				if strings.Contains(line, removed) {
					t.Fatalf("advertised %s", removed)
				}
			}
		}
		if len(refs) != 3 || !strings.Contains(string(data), "#EXT-X-DISCONTINUITY\n") {
			t.Fatal("incomplete live window")
		}
		return refs
	}
	old, next := window(3119483), window(3119484)
	for i := range 2 {
		before, _, _ := strings.Cut(old[i+1], "?")
		after, query, ok := strings.Cut(next[i], "?")
		if !ok || before != after || after != fmt.Sprintf("s%d", 3119484+i) || old[i+1] == next[i] {
			t.Fatal("overlapping fragment path changed or stale token")
		}
		if _, err := origin.OpenMedia(t.Context(), "user", id, "s0?"+query, "GET", ""); !errors.Is(err, ErrNotFound) {
			t.Fatal("token not bound to path")
		}
		for j, ref := range []string{old[i+1], next[i]} {
			resp, err := origin.OpenMedia(t.Context(), "user", id, ref, "GET", "bytes=0-1")
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			query := resp.Request.URL.Query()
			if resp.StatusCode != 206 || query.Get("window") != fmt.Sprint(3119483+j) || query.Get("sn") != fmt.Sprint(3119484+i) {
				t.Fatal("replica did not fetch the matching fragment and window")
			}
		}
	}
}

func TestPlaylistSpoolBoundAndCleanup(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	f := newFake(t)
	s := newService(t, f)
	if !s.healthy(t.Context()) {
		t.Fatal("health check failed")
	}
	id := resolvedSession(t, s)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var bodies []io.ReadCloser
	for range maxPlaylists {
		r, err := s.OpenMedia(ctx, "user", id, "0.m3u8", "GET", "")
		if err != nil {
			t.Fatal(err)
		}
		bodies = append(bodies, r.Body)
	}
	if _, err := s.OpenMedia(ctx, "user", id, "0.m3u8", "GET", ""); !errors.Is(err, ErrBusy) {
		t.Fatalf("missing spool bound: %v", err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatal("spools not unlinked")
	}
	cancel()
	deadline := time.Now().Add(time.Second)
	for {
		s.mu.Lock()
		active := s.playlistCount
		s.mu.Unlock()
		if active == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("cancellation leaked spools")
		}
		time.Sleep(time.Millisecond)
	}
	for _, body := range bodies {
		if _, err := body.Read(make([]byte, 1)); err == nil {
			t.Fatal("spool still open")
		}
		body.Close()
	}
	// Even a failure near the end of a large rewrite must return an error,
	// not a successful response with a partial playlist.
	invalid := "#EXTM3U\n" + strings.Repeat("#EXTINF:5,\n/videoplayback\n", 2000) + "#EXT-X-SKIP:SKIPPED-SEGMENTS=1\n"
	s.client.CloseIdleConnections()
	s.client.Transport = playlistTransport(invalid)
	if resp, err := s.OpenMedia(t.Context(), "user", id, "0.m3u8", "GET", ""); resp != nil || !errors.Is(err, ErrInvalidManifest) {
		t.Fatal("accepted partial playlist")
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 || s.playlistCount != 0 {
		t.Fatal("failed rewrite leaked spool or slot")
	}
}

type playlistTransport string

func (p playlistTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(p)))}, nil
}

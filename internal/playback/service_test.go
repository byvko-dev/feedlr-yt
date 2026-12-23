package playback

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const testHost = "rr1---sn-test.googlevideo.com"

// The real Rust core calls the loopback player. Only Go's media transport is redirected.
type fakeYouTube struct {
	server       *httptest.Server
	coreServer   *httptest.Server
	sequence     atomic.Int64
	replay       atomic.Bool
	redirect     atomic.Bool
	client       *http.Client
	extractions  atomic.Int64
	probes       atomic.Int64
	videoMedia   atomic.Int64
	fail         atomic.Bool
	expired      atomic.Bool
	invalid      atomic.Bool
	stall        atomic.Bool
	disconnected chan struct{}
}

func mp4Head() []byte {
	data := make([]byte, 1048576)
	for _, box := range []struct {
		offset, size int
		kind         string
	}{{0, 24, "ftyp"}, {24, 76, "moov"}, {100, 101, "sidx"}, {201, 1000, "moof"}} {
		binary.BigEndian.PutUint32(data[box.offset:], uint32(box.size))
		copy(data[box.offset+4:], box.kind)
	}
	return data
}

func newFake(t *testing.T) *fakeYouTube {
	t.Helper()
	f := &fakeYouTube{disconnected: make(chan struct{}, 16)}
	media := mp4Head()
	f.coreServer = httptest.NewServer(http.HandlerFunc(f.player))
	t.Cleanup(f.coreServer.Close)
	f.server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != testHost || !strings.Contains(r.UserAgent(), "Safari") {
			http.NotFound(w, r)
			return
		}
		switch r.URL.Path {
		case "/master":
			fmt.Fprint(w, `#EXTM3U
#EXT-X-MEDIA:URI="audio.m3u8",TYPE=AUDIO,GROUP-ID="234",NAME="Default",DEFAULT=YES
#EXT-X-STREAM-INF:BANDWIDTH=24000000,CODECS="vp09.00.51.08,mp4a.40.2",RESOLUTION=3840x2160,FRAME-RATE=60,AUDIO="234"
video.m3u8
`)
			return
		case "/video.m3u8", "/audio.m3u8":
			kind := strings.TrimSuffix(r.URL.Path[1:], ".m3u8")
			fmt.Fprintf(w, "#EXTM3U\n#EXT-X-MEDIA-SEQUENCE:%d\n#EXT-X-MAP:URI=\"/videoplayback?mime=%s/mp4\",BYTERANGE=\"100@0\"\n#EXTINF:5,\n%s\n", f.sequence.Add(1), kind, mediaFixtureURL(time.Now().Add(time.Hour).Unix(), kind+"/mp4", kind))
			return
		case "/videoplayback":
		default:
			http.NotFound(w, r)
			return
		}
		if f.redirect.Load() {
			http.Redirect(w, r, "https://example.invalid/", 302)
			return
		}
		if r.URL.Query().Get("mime") == "video/mp4" {
			f.videoMedia.Add(1)
		}
		if f.fail.Load() {
			http.Error(w, "unavailable "+r.URL.RawQuery, 503)
			return
		}
		w.Header().Set("Content-Type", r.URL.Query().Get("mime"))
		var first, last int64
		if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &first, &last); err != nil {
			f.probes.Add(1)
			w.Write(media[:65536])
			return
		}
		if last < first {
			w.WriteHeader(416)
			return
		}
		w.Header().Set("Content-Length", strconv.FormatInt(last-first+1, 10))
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", first, last, len(media)))
		w.Header().Set("Accept-Ranges", "bytes")
		w.WriteHeader(206)
		if f.stall.Load() {
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			select {
			case f.disconnected <- struct{}{}:
			default:
			}
			return
		}
		_, _ = w.Write(media[first : last+1])
	}))
	f.server.Config.ErrorLog = log.New(io.Discard, "", 0)
	f.server.StartTLS()
	t.Cleanup(f.server.Close)
	transport := f.server.Client().Transport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{RootCAs: transport.TLSClientConfig.RootCAs, ServerName: "example.com"}
	transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, f.server.Listener.Addr().String())
	}
	f.client = &http.Client{Transport: transport}
	return f
}

func mediaFixtureURL(exp int64, mime, id string) string {
	return "https://" + testHost + "/videoplayback?" + url.Values{"expire": {strconv.FormatInt(exp, 10)}, "mime": {mime}, "clen": {"1048576"}, "dur": {"60.000"}, "id": {id}}.Encode()
}

// player answers YouTube's player API for a video with one audio and one video stream.
func (f *fakeYouTube) player(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "" {
		http.NotFound(w, r)
		return
	}
	var body struct {
		VideoID string `json:"videoId"`
		Context struct {
			Client struct {
				VisitorData string `json:"visitorData"`
			} `json:"client"`
		} `json:"context"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	if r.URL.Path == "/youtubei/v1/visitor_id" {
		fmt.Fprint(w, `{"responseContext":{"visitorData":"test-visitor"}}`)
		return
	}
	if r.URL.Path != "/youtubei/v1/player" || body.Context.Client.VisitorData != "test-visitor" || r.Header.Get("X-Goog-Visitor-Id") != "test-visitor" {
		http.Error(w, "bad request", 400)
		return
	}
	f.extractions.Add(1)
	if f.fail.Load() || body.VideoID == "missing0000" {
		fmt.Fprint(w, `{"playabilityStatus":{"status":"ERROR","reason":"Video unavailable"}}`)
		return
	}
	if f.invalid.Load() {
		fmt.Fprint(w, `{"playabilityStatus":{"status":"OK"},"streamingData":{"hlsManifestUrl":"https://example.org/bad"}}`)
		return
	}
	exp := time.Now().Add(time.Hour).Unix()
	if f.expired.Load() {
		exp -= 4000
	}
	if body.VideoID == "vodformats1" {
		// This AVC/AAC pair is eligible for Core's process-local HLS delivery.
		// Feedlr needs the upstream master, including its 4K VP9 rendition.
		fmt.Fprintf(w, `{"playabilityStatus":{"status":"OK"},"videoDetails":{"lengthSeconds":"60"},
			"streamingData":{"hlsManifestUrl":"https://%s/master?expire=%d","adaptiveFormats":[
				{"itag":137,"mimeType":"video/mp4; codecs=\"avc1.640028\"","height":1080,"width":1920,
				 "url":%q,"contentLength":"1048576","initRange":{"start":"0","end":"99"},"indexRange":{"start":"100","end":"200"}},
				{"itag":140,"mimeType":"audio/mp4; codecs=\"mp4a.40.2\"","audioSampleRate":"44100",
				 "url":%q,"contentLength":"1048576","initRange":{"start":"0","end":"99"},"indexRange":{"start":"100","end":"200"}}
			]}}`, testHost, exp, mediaFixtureURL(exp, "video/mp4", "137"), mediaFixtureURL(exp, "audio/mp4", "140"))
		return
	}
	fmt.Fprintf(w, `{"playabilityStatus":{"status":"OK"},"videoDetails":{"isLive":%t},"streamingData":{"hlsManifestUrl":"https://%s/master?expire=%d"}}`, !f.replay.Load(), testHost, exp)
}

func newService(t *testing.T, f *fakeYouTube) *Service {
	t.Helper()
	s, err := New(Config{HTTPClient: f.client})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	s.coreBaseURL = f.coreServer.URL
	return s
}

func childSegment(t *testing.T, s *Service, id, child string) string {
	t.Helper()
	r, err := s.OpenMedia(t.Context(), "user", id, child, "GET", "")
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	data, err := io.ReadAll(r.Body)
	if err != nil || r.Header.Get("Content-Type") != HLSContentType || strings.Contains(string(data), "videoplayback") || !strings.Contains(string(data), `#EXT-X-MAP:URI="s`) || !strings.Contains(string(data), `BYTERANGE="100@0"`) {
		t.Fatalf("child: %v %s", err, data)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	return lines[len(lines)-1]
}

func resolvedSession(t *testing.T, s *Service) string {
	t.Helper()
	r := s.Resolve(context.Background(), "user", "dQw4w9WgXcQ")
	if r.Mode != "native" {
		t.Fatalf("resolve: %+v", r)
	}
	return strings.Split(r.ManifestURL, "/")[3]
}

func TestVODKeepsUpstreamHLSWhenCoreCanServeLocalDelivery(t *testing.T) {
	s := newService(t, newFake(t))
	r := s.Resolve(t.Context(), "user", "vodformats1")
	if r.Mode != "native" || r.IsLive || !strings.HasPrefix(r.ManifestURL, "/api/playback/") {
		t.Fatalf("VOD resolution: %+v", r)
	}
	if len(r.Qualities) != 1 || r.Qualities[0] != (Quality{Width: 3840, Height: 2160}) {
		t.Fatalf("lost upstream qualities: %+v", r.Qualities)
	}
	id := strings.Split(r.ManifestURL, "/")[3]
	master, err := s.Manifest("user", id)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(master), "://") || !strings.Contains(string(master), `CODECS="vp09.00.51.08,mp4a.40.2"`) {
		t.Fatalf("expected rewritten upstream master: %s", master)
	}
	childSegment(t, s, id, "0.m3u8")
	childSegment(t, s, id, "1.m3u8")
}

func TestManifestRewriteAuthorizationAndRanges(t *testing.T) {
	f := newFake(t)
	s := newService(t, f)
	id := resolvedSession(t, s)
	data, err := s.Manifest("user", id)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "googlevideo") || strings.Contains(string(data), "secret") || strings.Contains(string(data), "expire=") {
		t.Fatal("upstream details leaked")
	}
	if _, err := s.Manifest("other", id); !errors.Is(err, ErrForbidden) {
		t.Fatalf("authorization: %v", err)
	}
	if _, err := s.Manifest("user", "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing: %v", err)
	}
	if _, err := s.OpenMedia(context.Background(), "other", id, "0", "GET", ""); !errors.Is(err, ErrForbidden) {
		t.Fatalf("media authorization: %v", err)
	}
	if _, err := s.OpenMedia(context.Background(), "user", id, "0", "GET", "bytes=0-1,4-5"); !errors.Is(err, ErrInvalidRange) {
		t.Fatalf("multi-range: %v", err)
	}
	segment := childSegment(t, s, id, "1.m3u8")
	r, err := s.OpenMedia(context.Background(), "user", id, segment, "GET", "bytes=100000-100127")
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(r.Body)
	r.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if r.StatusCode != 206 || r.ContentLength != 128 || len(body) != 128 || r.Header.Get("Content-Range") != "bytes 100000-100127/1048576" {
		t.Fatal("range semantics changed")
	}
	f.fail.Store(true)
	r, err = s.OpenMedia(context.Background(), "user", id, segment, "GET", "bytes=0-100")
	if err != nil {
		t.Fatal(err)
	}
	body, err = io.ReadAll(r.Body)
	r.Body.Close()
	if err != nil || r.StatusCode != 503 || string(body) != "Media unavailable\n" || r.ContentLength != int64(len(body)) {
		t.Fatal("unsafe upstream error response")
	}
	s.mu.Lock()
	s.sessions[id].ExpiresAt = time.Now().Add(-time.Second)
	s.mu.Unlock()
	if _, err := s.Manifest("user", id); !errors.Is(err, ErrExpired) {
		t.Fatalf("expiry: %v", err)
	}
}

func TestHealthCoalescingCircuitRecoveryAndIndividualFailures(t *testing.T) {
	f := newFake(t)
	s := newService(t, f)
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if !s.healthy(context.Background()) {
				t.Error("health failed")
			}
		}()
	}
	wg.Wait()
	if f.extractions.Load() != 1 || f.probes.Load() != 2 {
		t.Fatalf("check was not shared: extractions=%d probes=%d", f.extractions.Load(), f.probes.Load())
	}
	r := s.Resolve(context.Background(), "user", "missing0000")
	if r.Mode != "iframe" {
		t.Fatal("missing video accepted")
	}
	if !s.healthy(context.Background()) {
		t.Fatal("individual failure opened circuit")
	}
	f.fail.Store(true)
	s.mu.Lock()
	s.health.validUntil = time.Time{}
	s.mu.Unlock()
	if s.healthy(context.Background()) {
		t.Fatal("outage healthy")
	}
	n := f.extractions.Load()
	if s.healthy(context.Background()) || f.extractions.Load() != n {
		t.Fatal("open circuit retried immediately")
	}
	f.fail.Store(false)
	s.mu.Lock()
	s.health.nextRetry = time.Time{}
	s.mu.Unlock()
	if !s.healthy(context.Background()) {
		t.Fatal("failed recovery")
	}
	if f.extractions.Load() != n+2 {
		t.Fatal("recovery did not verify both videos")
	}
}

func TestStreamingCancellationAndConcurrency(t *testing.T) {
	f := newFake(t)
	s := newService(t, f)
	id := resolvedSession(t, s)
	segment := childSegment(t, s, id, "0.m3u8")
	f.stall.Store(true)
	var bodies []io.ReadCloser
	for i := 0; i < 8; i++ {
		r, err := s.OpenMedia(context.Background(), "user", id, segment, "GET", "bytes=0-65535")
		if err != nil {
			t.Fatal(err)
		}
		bodies = append(bodies, r.Body)
	}
	if _, err := s.OpenMedia(context.Background(), "user", id, segment, "GET", ""); !errors.Is(err, ErrBusy) {
		t.Fatalf("expected concurrency bound: %v", err)
	}
	for _, b := range bodies {
		b.Close()
		b.Close()
	}
	select {
	case <-f.disconnected:
	case <-time.After(time.Second):
		t.Fatal("body close did not cancel upstream")
	}
	s.mu.Lock()
	count := s.mediaCount
	s.mu.Unlock()
	if count != 0 {
		t.Fatalf("leaked media slots: %d", count)
	}
	ctx, cancel := context.WithCancel(context.Background())
	r, err := s.OpenMedia(ctx, "user", id, segment, "GET", "bytes=0-65535")
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	_, err = r.Body.Read(make([]byte, 1))
	r.Body.Close()
	if err == nil {
		t.Fatal("canceled context still reads")
	}
}

func TestLiveCacheTransitionsToReplay(t *testing.T) {
	f := newFake(t)
	s := newService(t, f)
	now := time.Now()
	s.now = func() time.Time { return now }
	if !s.healthy(t.Context()) {
		t.Fatal("health check failed")
	}
	resolve := func() Result {
		r := s.Resolve(t.Context(), "user", "dQw4w9WgXcQ")
		if r.Mode != "native" {
			t.Fatal(r.Reason)
		}
		return r
	}
	live := resolve()
	f.replay.Store(true)
	if !live.IsLive || !resolve().IsLive {
		t.Fatal("lost live result before TTL")
	}
	now = now.Add(liveCacheTTL)
	if resolve().IsLive {
		t.Fatal("stale live result after broadcast ended")
	}
	n := f.extractions.Load()
	now = now.Add(liveCacheTTL)
	if resolve().IsLive || f.extractions.Load() != n {
		t.Fatal("VOD was not cached")
	}
	if _, err := s.Manifest("user", strings.Split(live.ManifestURL, "/")[3]); err != nil {
		t.Fatalf("cache invalidated session: %v", err)
	}
}

func TestExpiredExtractionAndBypass(t *testing.T) {
	f := newFake(t)
	s := newService(t, f)
	if r := s.Resolve(context.Background(), "", "dQw4w9WgXcQ"); r.Reason != "guest" {
		t.Fatal(r)
	}
	s.config.ForceIframe = true
	if r := s.Resolve(context.Background(), "user", "dQw4w9WgXcQ"); r.Reason != "disabled" {
		t.Fatal(r)
	}
	s.config.ForceIframe = false
	if f.extractions.Load() != 0 {
		t.Fatal("bypass asked YouTube")
	}
	if !s.healthy(t.Context()) {
		t.Fatal("health check failed")
	}
	resolvedSession(t, s)
	n := f.extractions.Load()
	resolvedSession(t, s)
	if f.extractions.Load() != n {
		t.Fatal("repeat resolution asked YouTube again")
	}
	s.mu.Lock()
	clear(s.extracted)
	s.mu.Unlock()
	f.expired.Store(true)
	if r := s.Resolve(context.Background(), "user", "dQw4w9WgXcQ"); r.Reason != "expired_urls" {
		t.Fatalf("unchanged expired URLs accepted: %+v", r)
	}
	f.expired.Store(false)
	f.invalid.Store(true)
	if r := s.Resolve(context.Background(), "user", "dQw4w9WgXcQ"); r.Reason != "invalid_manifest" {
		t.Fatalf("invalid manifest accepted: %+v", r)
	}
}

func TestResolverHonorsCallerDeadline(t *testing.T) {
	release := make(chan struct{})
	stall := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	defer stall.Close()
	defer close(release)
	s, err := New(Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.coreBaseURL = stall.URL
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()
	start := time.Now()
	if r := s.Resolve(ctx, "user", "dQw4w9WgXcQ"); r.Reason != "resolution_timeout" {
		t.Fatal(r)
	}
	if time.Since(start) > time.Second {
		t.Fatal("caller deadline ignored")
	}
}

type memoryStore struct {
	mu       sync.Mutex
	sessions map[string][4]any
	fail     bool
}

func (m *memoryStore) SavePlaybackSession(_ context.Context, id, userID string, manifest, resources []byte, expiresAt time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail {
		return errors.New("store unavailable")
	}
	m.sessions[id] = [4]any{userID, manifest, resources, expiresAt}
	return nil
}

func (m *memoryStore) GetPlaybackSession(_ context.Context, id string) (string, []byte, []byte, time.Time, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.sessions[id]
	if !ok {
		return "", nil, nil, time.Time{}, errors.New("not found")
	}
	return v[0].(string), v[1].([]byte), v[2].([]byte), v[3].(time.Time), nil
}

// A player's follow-up requests may reach a replica that did not resolve it.
func TestSharedStoreServesSessionsOnOtherReplicas(t *testing.T) {
	f := newFake(t)
	store := &memoryStore{sessions: map[string][4]any{}}
	replicas := make([]*Service, 2)
	for i := range replicas {
		s, err := New(Config{HTTPClient: f.client, Store: store})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(s.Close)
		s.coreBaseURL = f.coreServer.URL
		replicas[i] = s
	}
	id := resolvedSession(t, replicas[0])
	want, err := replicas[0].Manifest("user", id)
	if err != nil {
		t.Fatal(err)
	}
	got, err := replicas[1].Manifest("user", id)
	if err != nil || string(got) != string(want) {
		t.Fatalf("manifest on other replica: %v", err)
	}
	if _, err := replicas[1].Manifest("other", id); !errors.Is(err, ErrForbidden) {
		t.Fatalf("other replica skipped authorization: %v", err)
	}
	segment := childSegment(t, replicas[0], id, "1.m3u8")
	r, err := replicas[1].OpenMedia(context.Background(), "user", id, segment, "GET", "bytes=0-127")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(r.Body)
	r.Body.Close()
	if r.StatusCode != 206 || len(body) != 128 {
		t.Fatalf("media on other replica: %d, %d bytes", r.StatusCode, len(body))
	}
	if _, err := replicas[1].Manifest("user", "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing: %v", err)
	}

	// A session other replicas cannot find must not be offered.
	store.fail = true
	if r := replicas[0].Resolve(context.Background(), "user", "dQw4w9WgXcQ"); r.Mode != "iframe" || r.Reason != "session_store" {
		t.Fatalf("resolve without store = %+v", r)
	}
}

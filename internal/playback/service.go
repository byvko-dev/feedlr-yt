// Package playback resolves videos through YouTube's player API into
// user-bound, short-lived same-origin HLS sessions. It never exposes extraction URLs to clients.
package playback

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cufee/feedlr-yt/internal/api/youtube/core"
	"golang.org/x/sync/singleflight"
)

var (
	ErrNotFound        = errors.New("playback session not found")
	ErrForbidden       = errors.New("playback session forbidden")
	ErrExpired         = errors.New("playback session expired")
	ErrBusy            = errors.New("playback concurrency limit")
	ErrInvalidRange    = errors.New("invalid byte range")
	ErrInvalidManifest = errors.New("invalid playback manifest")
	videoIDPattern     = regexp.MustCompile(`^[A-Za-z0-9_-]{11}$`)
	rangePattern       = regexp.MustCompile(`^bytes=(?:[0-9]+-[0-9]*|-[0-9]+)$`)
	googleVideoHost    = regexp.MustCompile(`^[a-zA-Z0-9-]+\.googlevideo\.com$`)
)

func ValidVideoID(id string) bool { return videoIDPattern.MatchString(id) }

type Config struct {
	ForceIframe bool
	// HTTPClient reaches googlevideo. The core owns player requests.
	HTTPClient *http.Client
	// Observe must be safe for concurrent calls; events and reasons are bounded.
	Observe func(event, reason string)
	// Store shares sessions with other replicas, so a player's manifest and
	// media requests may reach any of them. Without it sessions stay local.
	Store Store
}

// Store persists sessions until they expire. Records hold signed media URLs.
type Store interface {
	SavePlaybackSession(ctx context.Context, id, userID string, manifest, resources []byte, expiresAt time.Time) error
	GetPlaybackSession(ctx context.Context, id string) (userID string, manifest, resources []byte, expiresAt time.Time, err error)
}
type Result struct {
	Mode          string       `json:"mode"`
	Reason        string       `json:"reason"`
	ManifestURL   string       `json:"manifestUrl,omitempty"`
	ExpiresAt     time.Time    `json:"expiresAt,omitzero"`
	Qualities     []Quality    `json:"qualities,omitempty"`
	AudioOnly     bool         `json:"audioOnly,omitempty"`
	AudioTracks   []AudioTrack `json:"audioTracks,omitempty"`
	SelectedAudio *AudioTrack  `json:"selectedAudio,omitempty"`
	IsLive        bool         `json:"isLive"`
}
type Quality struct {
	Width  int `json:"width"`
	Height int `json:"height"`
}
type session struct {
	UserID    string
	Manifest  []byte
	Resources resources
	ExpiresAt time.Time
	Created   time.Time
}
type Service struct {
	config        Config
	core          *core.Client
	coreBaseURL   string // loopback player fixture in tests
	client        *http.Client
	ctx           context.Context
	cancel        context.CancelFunc
	now           func() time.Time
	mu            sync.Mutex
	sessions      map[string]*session
	resolving     map[string]int
	media         map[string]int
	resolveCount  int
	mediaCount    int
	playlistCount int
	flight        singleflight.Group
	// extracted keeps each video's resolution while its URLs stay usable, so
	// reopening a video or renewing a session skips asking YouTube again.
	extracted   map[string]*resolved
	extractions chan struct{}
	health      healthState
}

func New(config Config) (*Service, error) {
	s := &Service{config: config, now: time.Now, sessions: map[string]*session{}, extracted: map[string]*resolved{}, resolving: map[string]int{}, media: map[string]int{}, extractions: make(chan struct{}, 8)}
	s.core = core.NewClient(nil)
	s.ctx, s.cancel = context.WithCancel(context.Background())
	if config.HTTPClient != nil {
		c := *config.HTTPClient
		s.client = &c
	} else {
		s.client = &http.Client{Transport: &http.Transport{Proxy: nil, DialContext: (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext, MaxIdleConns: 100, MaxIdleConnsPerHost: 64, IdleConnTimeout: 90 * time.Second, ResponseHeaderTimeout: 8 * time.Second, TLSHandshakeTimeout: 5 * time.Second}}
	}
	// A redirect must never turn a signed media URL into an SSRF.
	s.client.CheckRedirect = func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }
	go s.healthLoop()
	return s, nil
}
func (s *Service) Close() { s.cancel(); s.client.CloseIdleConnections() }
func (s *Service) observe(event, reason string) {
	if s.config.Observe != nil {
		s.config.Observe(event, reason)
	}
}
func (s *Service) fallback(reason string) Result {
	s.observe("resolution", reason)
	return Result{Mode: "iframe", Reason: reason}
}

func (s *Service) Resolve(ctx context.Context, userID, videoID string) Result {
	return s.resolve(ctx, userID, videoID, nil)
}

// ResolveAudio creates an audio-only session: neither the manifest nor its
// resource allowlist exposes a video stream. Shared health checks still probe
// both audio and video, independently of the viewer's selected playback mode.
func (s *Service) ResolveAudio(ctx context.Context, userID, videoID string) Result {
	return s.ResolveAudioTrack(ctx, userID, videoID, AudioTrack{})
}

// ResolveAudioTrack keeps the viewer's rendition when switching to audio only.
func (s *Service) ResolveAudioTrack(ctx context.Context, userID, videoID string, track AudioTrack) Result {
	return s.resolve(ctx, userID, videoID, &track)
}

func (s *Service) resolve(ctx context.Context, userID, videoID string, audio *AudioTrack) Result {
	if userID == "" {
		return s.fallback("guest")
	}
	if s.config.ForceIframe {
		return s.fallback("disabled")
	}
	if !ValidVideoID(videoID) {
		return s.fallback("invalid_video")
	}
	ctx, cancel := context.WithTimeout(ctx, ResolveTimeout)
	defer cancel()
	s.mu.Lock()
	s.health.lastRequested = s.now()
	if s.resolveCount >= 8 || s.resolving[userID] >= 2 {
		s.mu.Unlock()
		return s.fallback("busy")
	}
	s.resolveCount++
	s.resolving[userID]++
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.resolveCount--
		s.resolving[userID]--
		if s.resolving[userID] == 0 {
			delete(s.resolving, userID)
		}
		s.mu.Unlock()
	}()
	if !s.Available() {
		return s.fallback("health_unavailable")
	}
	// Coalesce extraction, but create a different opaque session for each user.
	ch := s.flight.DoChan(videoID, func() (any, error) { return s.extractShared(videoID) })
	var r *resolved
	select {
	case <-ctx.Done():
		return s.fallback("resolution_timeout")
	case result := <-ch:
		if result.Err != nil {
			if errors.Is(result.Err, ErrInvalidManifest) {
				return s.fallback("invalid_manifest")
			}
			if errors.Is(result.Err, ErrBusy) {
				return s.fallback("busy")
			}
			if errors.Is(result.Err, ErrExpired) {
				return s.fallback("expired_urls")
			}
			return s.fallback("video_unavailable")
		}
		r = result.Val.(*resolved)
	}
	if !r.ExpiresAt.After(s.now().Add(2 * time.Minute)) {
		return s.fallback("expired_urls")
	}
	var entropy [24]byte
	if _, err := rand.Read(entropy[:]); err != nil {
		return s.fallback("internal_error")
	}
	id := base64.RawURLEncoding.EncodeToString(entropy[:])
	result := Result{Mode: "native", Reason: "ready", ManifestURL: "/api/playback/" + id + "/manifest.m3u8", ExpiresAt: r.ExpiresAt, Qualities: r.Qualities, AudioOnly: audio != nil, IsLive: r.IsLive}
	manifest, targets, err := r.manifest(audio, &result)
	if err != nil {
		return s.fallback("invalid_manifest")
	}
	s.mu.Lock()
	var oldestID string
	var oldest time.Time
	count := 0
	for key, v := range s.sessions {
		if !v.ExpiresAt.After(s.now()) {
			delete(s.sessions, key)
			continue
		}
		if v.UserID == userID {
			count++
			if oldestID == "" || v.Created.Before(oldest) {
				oldestID = key
				oldest = v.Created
			}
		}
	}
	if count >= 8 {
		delete(s.sessions, oldestID)
	}
	if len(s.sessions) >= 2048 {
		s.mu.Unlock()
		return s.fallback("busy")
	}
	s.sessions[id] = &session{userID, manifest, targets, r.ExpiresAt, s.now()}
	s.mu.Unlock()
	if s.config.Store != nil {
		resources, err := json.Marshal(targets)
		if err == nil {
			err = s.config.Store.SavePlaybackSession(ctx, id, userID, manifest, resources, r.ExpiresAt)
		}
		if err != nil {
			// Other replicas could not serve this session's requests.
			s.mu.Lock()
			delete(s.sessions, id)
			s.mu.Unlock()
			return s.fallback("session_store")
		}
	}
	s.observe("resolution", "native")
	return result
}

// ResolveTimeout bounds the anonymous core call and the master playlist fetch.
const ResolveTimeout = 8 * time.Second

// cacheMargin keeps a cached resolution only while a new session from it
// still lasts long enough to be worth playing before renewal.
const cacheMargin = 30 * time.Minute

// Re-check live status promptly when a broadcast becomes a replay, without
// shortening the lifetime of any session already playing that broadcast.
const liveCacheTTL = 30 * time.Second

// Prefetch starts resolving a video for a signed-in viewer without creating a
// session, so a following Resolve finds it cached or already in flight.
func (s *Service) Prefetch(userID, videoID string) {
	if userID == "" || s.config.ForceIframe || !ValidVideoID(videoID) {
		return
	}
	s.flight.DoChan(videoID, func() (any, error) { return s.extractShared(videoID) })
}

// extractShared returns the cached resolution or extracts one. Callers
// coalesce it per video; detached, shared work remains bounded when a
// caller disconnects early.
func (s *Service) extractShared(videoID string) (any, error) {
	s.mu.Lock()
	cached := s.extracted[videoID]
	s.mu.Unlock()
	if cached != nil && cached.cacheUntil.After(s.now()) {
		return cached, nil
	}
	select {
	case s.extractions <- struct{}{}:
	default:
		return nil, ErrBusy
	}
	defer func() { <-s.extractions }()
	work, cancel := context.WithTimeout(s.ctx, ResolveTimeout)
	defer cancel()
	r, err := s.extract(work, videoID)
	if err == nil {
		now := s.now()
		r.cacheUntil = r.ExpiresAt.Add(-cacheMargin)
		if r.IsLive && r.cacheUntil.After(now.Add(liveCacheTTL)) {
			r.cacheUntil = now.Add(liveCacheTTL)
		}
		s.mu.Lock()
		for id, v := range s.extracted {
			if !v.cacheUntil.After(now) {
				delete(s.extracted, id)
			}
		}
		if len(s.extracted) < 256 {
			s.extracted[videoID] = r
		}
		s.mu.Unlock()
	}
	return r, err
}

// request fetches a signed googlevideo URL as the app it was issued for.
func (s *Service) request(ctx context.Context, method, target, byteRange string, headers map[string]string) (*http.Response, error) {
	_, expiry, err := mediaURL(nil, target)
	if err != nil {
		return nil, err
	}
	if !expiry.IsZero() && !expiry.After(s.now()) {
		return nil, ErrExpired
	}
	req, err := http.NewRequestWithContext(ctx, method, target, nil)
	if err != nil {
		return nil, err
	}
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	req.Header.Set("Accept-Encoding", "identity")
	if byteRange != "" {
		req.Header.Set("Range", byteRange)
	}
	return s.client.Do(req)
}
func (s *Service) lookup(userID, id string) (*session, error) {
	v := s.sessions[id]
	if v == nil {
		return nil, ErrNotFound
	}
	if userID == "" || v.UserID != userID {
		return nil, ErrForbidden
	}
	if !v.ExpiresAt.After(s.now()) {
		delete(s.sessions, id)
		return nil, ErrExpired
	}
	return v, nil
}

// load copies a session another replica created into this one.
func (s *Service) load(id string) {
	if s.config.Store == nil {
		return
	}
	s.mu.Lock()
	_, ok := s.sessions[id]
	s.mu.Unlock()
	if ok {
		return
	}
	ctx, cancel := context.WithTimeout(s.ctx, 3*time.Second)
	defer cancel()
	userID, manifest, raw, expiresAt, err := s.config.Store.GetPlaybackSession(ctx, id)
	if err != nil {
		return
	}
	var targets resources
	if err := json.Unmarshal(raw, &targets); err != nil || len(targets.Key) != 32 {
		return
	}
	s.mu.Lock()
	if _, ok := s.sessions[id]; !ok && len(s.sessions) < 2048 {
		s.sessions[id] = &session{userID, manifest, targets, expiresAt, s.now()}
	}
	s.mu.Unlock()
}

func (s *Service) Manifest(userID, id string) ([]byte, error) {
	s.load(id)
	s.mu.Lock()
	defer s.mu.Unlock()
	v, err := s.lookup(userID, id)
	if err != nil {
		return nil, err
	}
	return append([]byte(nil), v.Manifest...), nil
}

// Bound the number of outstanding spools, including slow downstream clients.
const maxPlaylists = 4

// OpenMedia takes the resource filename including its opaque ?t= query.
// It returns a streaming response. The caller MUST close Body, including
// for HEAD and error HTTP statuses; Close cancels upstream work and frees a slot.
func (s *Service) OpenMedia(ctx context.Context, userID, id, resourceID, method, byteRange string) (*http.Response, error) {
	if method != http.MethodGet && method != http.MethodHead {
		return nil, ErrForbidden
	}
	if byteRange != "" && (!rangePattern.MatchString(byteRange) || len(byteRange) > 80) {
		return nil, ErrInvalidRange
	}
	s.load(id)
	s.mu.Lock()
	v, err := s.lookup(userID, id)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	path, _, _ := strings.Cut(resourceID, "?")
	playlist := strings.HasSuffix(path, ".m3u8")
	if s.mediaCount >= 64 || s.media[userID] >= 8 || (playlist && s.playlistCount >= maxPlaylists) {
		s.mu.Unlock()
		return nil, ErrBusy
	}
	s.mediaCount++
	if playlist {
		s.playlistCount++
	}
	s.media[userID]++
	s.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	release := func() {
		cancel()
		s.mu.Lock()
		s.mediaCount--
		if playlist {
			s.playlistCount--
		}
		s.media[userID]--
		if s.media[userID] == 0 {
			delete(s.media, userID)
		}
		s.mu.Unlock()
	}
	r, err := s.openResource(ctx, v.Resources, resourceID, method, byteRange)
	if err != nil {
		release()
		s.observe("media", "upstream_error")
		return nil, err
	}
	if r.StatusCode >= 400 {
		s.observe("media", "upstream_status")
	}
	if r.StatusCode >= 300 {
		// Upstream diagnostic pages can contain signed URLs.
		// Preserve the status (and a 416 Content-Range), never its error body.
		r.Body.Close()
		if r.StatusCode < 400 {
			r.StatusCode = http.StatusBadGateway
		}
		const message = "Media unavailable\n"
		r.Body = io.NopCloser(strings.NewReader(message))
		r.ContentLength = int64(len(message))
		r.Header.Set("Content-Length", strconv.Itoa(len(message)))
		r.Header.Set("Content-Type", "text/plain; charset=utf-8")
		r.Header.Del("Location")
		r.Header.Del("Set-Cookie")
	}
	body := &releasedBody{ReadCloser: r.Body, release: release}
	if playlist {
		// Unlike an HTTP body, an open spool does not observe cancellation.
		context.AfterFunc(ctx, func() { body.Close() })
	}
	r.Body = body
	return r, nil
}

type releasedBody struct {
	io.ReadCloser
	once    sync.Once
	release func()
}

func (b *releasedBody) Close() error {
	var err error
	b.once.Do(func() { err = b.ReadCloser.Close(); b.release() })
	return err
}

package playback

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

var healthVideos = [2]string{"jNQXAC9IVRw", "aqz-KE-bpKQ"}

type healthState struct {
	lastRequested time.Time
	validUntil    time.Time
	nextRetry     time.Time
	open          bool
	failures      int
	interior      bool
	checking      chan struct{}
}

// Available starts a background media probe on a cold or stale replica.
// It never makes a viewer wait: an extraction is as slow as a check, so an
// expired result starts a new check in the background instead.
func (s *Service) Available() bool {
	if s.config.ForceIframe {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if s.health.open && now.Before(s.health.nextRetry) {
		return false
	}
	if !now.Before(s.health.validUntil) && s.health.checking == nil {
		s.health.checking = make(chan struct{})
		go s.checkHealth(s.health.checking, s.health.open, s.health.interior)
	}
	return true
}

// healthy shares a bounded check independently of any one viewer's cancellation.
// Cached failure immediately falls back until the next retry window.
func (s *Service) healthy(ctx context.Context) bool {
	s.mu.Lock()
	now := s.now()
	if now.Before(s.health.validUntil) {
		s.mu.Unlock()
		return true
	}
	if s.health.open && now.Before(s.health.nextRetry) {
		s.mu.Unlock()
		return false
	}
	done := s.health.checking
	if done == nil {
		done = make(chan struct{})
		s.health.checking = done
		go s.checkHealth(done, s.health.open, s.health.interior)
	}
	s.mu.Unlock()
	select {
	case <-ctx.Done():
		return false
	case <-done:
	}
	s.mu.Lock()
	ok := s.now().Before(s.health.validUntil)
	s.mu.Unlock()
	return ok
}
func (s *Service) checkHealth(done chan struct{}, recovering, interior bool) {
	// Each video gets its own budget so the second can distinguish a
	// restricted probe video from a failure of extraction as a whole.
	check := func(id string) bool {
		ctx, cancel := context.WithTimeout(s.ctx, ResolveTimeout)
		defer cancel()
		return s.probe(ctx, id, interior) == nil
	}
	first := check(healthVideos[0])
	ok := first
	if recovering || !first {
		second := check(healthVideos[1])
		if recovering {
			ok = first && second
		} else {
			ok = second
		}
	}
	s.mu.Lock()
	s.health.interior = !interior
	if ok {
		s.health.open = false
		s.health.failures = 0
		s.health.validUntil = s.now().Add(2 * time.Minute)
		s.health.nextRetry = time.Time{}
	} else {
		s.health.open = true
		s.health.validUntil = time.Time{}
		s.health.failures++
		backoff := time.Minute << min(s.health.failures-1, 3)
		if backoff > 5*time.Minute {
			backoff = 5 * time.Minute
		}
		s.health.nextRetry = s.now().Add(backoff)
	}
	s.health.checking = nil
	close(done)
	s.mu.Unlock()
	if ok {
		s.observe("health", "healthy")
	} else {
		s.observe("health", "unavailable")
	}
}
func (s *Service) healthLoop() {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
			s.mu.Lock()
			active := !s.health.lastRequested.IsZero() && s.now().Sub(s.health.lastRequested) < 10*time.Minute
			for id, v := range s.sessions {
				if !v.ExpiresAt.After(s.now()) {
					delete(s.sessions, id)
				}
			}
			s.mu.Unlock()
			if active {
				ctx, cancel := context.WithTimeout(s.ctx, 8*time.Second)
				s.healthy(ctx)
				cancel()
			}
		}
	}
}
func (s *Service) probe(ctx context.Context, id string, interior bool) error {
	r, err := s.extract(ctx, id)
	if err != nil {
		return err
	}
	for _, playlist := range []string{r.selectAudio(AudioTrack{}).url, r.Video} {
		child, err := s.request(ctx, http.MethodGet, playlist, "", r.Headers)
		if err != nil {
			return err
		}
		base, _ := url.Parse(playlist)
		var segment string
		scan := bufio.NewScanner(io.LimitReader(child.Body, 1<<20))
		if child.StatusCode == 200 && scan.Scan() && scan.Text() == "#EXTM3U" {
			for scan.Scan() {
				line := strings.TrimSpace(scan.Text())
				if line == "" || strings.HasPrefix(line, "#") {
					continue
				}
				second := segment != ""
				segment = line
				if !interior || second {
					break
				}
			}
		}
		child.Body.Close()
		u, _, err := mediaURL(base, segment)
		if err != nil {
			return err
		}
		response, err := s.request(ctx, http.MethodGet, u.String(), "", r.Headers)
		if err != nil {
			return err
		}
		err = validateProbe(response)
		response.Body.Close()
		if err != nil {
			return err
		}
	}
	return nil
}
func validateProbe(r *http.Response) error {
	if r.StatusCode != http.StatusOK {
		return fmt.Errorf("invalid segment response")
	}
	mime := strings.SplitN(r.Header.Get("Content-Type"), ";", 2)[0]
	if !strings.HasPrefix(mime, "audio/") && !strings.HasPrefix(mime, "video/") && mime != "application/octet-stream" {
		return fmt.Errorf("invalid media content type")
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, 65536))
	if err != nil || len(data) < 376 || (r.ContentLength >= 0 && int64(len(data)) != min(r.ContentLength, 65536)) {
		return fmt.Errorf("incomplete probe bytes")
	}
	// Packed AAC with ID3 timestamps, MPEG-TS or fragmented MP4.
	if string(data[:3]) == "ID3" || (data[0] == 0x47 && data[188] == 0x47) || (data[0] == 0xff && data[1]&0xf6 == 0xf0) {
		return nil
	}
	switch string(data[4:8]) {
	case "ftyp", "styp", "moof", "sidx":
		return nil
	}
	return fmt.Errorf("invalid media signature")
}

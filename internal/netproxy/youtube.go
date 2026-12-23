package netproxy

import (
	stdErrors "errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/cufee/feedlr-yt/internal/metrics"
	"github.com/pkg/errors"
)

const youtubeProxyScope = "youtube"

type ProxyPool struct {
	proxies  []*url.URL
	next     atomic.Uint64
	recorder *metrics.Recorder
}

func NewProxyPool(raw string, recorder *metrics.Recorder) (*ProxyPool, error) {
	values := splitProxyList(raw)
	if len(values) == 0 {
		recorder.ObserveProxyEvent(youtubeProxyScope, "config_empty", nil)
		return nil, nil
	}

	proxies := make([]*url.URL, 0, len(values))
	for _, value := range values {
		parsed, err := url.Parse(value)
		if err != nil || parsed.Scheme == "" || parsed.Hostname() == "" {
			// A malformed URL may still contain proxy credentials.
			cfgErr := errors.Errorf("invalid proxy URL at position %d", len(proxies)+1)
			recorder.ObserveProxyEvent(youtubeProxyScope, "config_invalid", cfgErr)
			recorder.ObserveProxyError(youtubeProxyScope, "config_parse", "invalid_url")
			return nil, cfgErr
		}
		switch parsed.Scheme {
		case "http", "https", "socks5", "socks5h":
		default:
			cfgErr := errors.Errorf("unsupported proxy scheme %q", parsed.Scheme)
			recorder.ObserveProxyEvent(youtubeProxyScope, "config_invalid", cfgErr)
			recorder.ObserveProxyError(youtubeProxyScope, "config_parse", "unsupported_scheme")
			return nil, cfgErr
		}
		proxies = append(proxies, parsed)
	}

	recorder.ObserveProxyEvent(youtubeProxyScope, "config_loaded", nil)
	return &ProxyPool{proxies: proxies, recorder: recorder}, nil
}

func (p *ProxyPool) Len() int {
	if p == nil {
		return 0
	}
	return len(p.proxies)
}

func (p *ProxyPool) Proxy(_ *http.Request) (*url.URL, error) {
	if p.Len() == 0 {
		return nil, nil
	}

	idx := p.next.Add(1) - 1
	p.recorder.ObserveProxyEvent(youtubeProxyScope, "select_proxy", nil)
	return p.proxies[idx%uint64(len(p.proxies))], nil
}

// Shared transports also serve unrelated podcast feeds and images. Recheck
// the destination on redirects without changing unrelated provider traffic.
func youtubeHost(r *http.Request) bool {
	host := strings.TrimSuffix(strings.ToLower(r.URL.Hostname()), ".")
	for _, domain := range []string{"ytimg.com", "yt3.ggpht.com", "yt3.googleusercontent.com", "youtube.com", "youtu.be", "youtube-nocookie.com", "youtube.googleapis.com", "youtubei.googleapis.com"} {
		if host == domain || strings.HasSuffix(host, "."+domain) {
			return true
		}
	}
	return false
}

func (p *ProxyPool) NewSharedTransport() *observedRoundTripper {
	rt := &observedRoundTripper{Transport: NewTransport(), shared: true}
	if p.Len() > 0 {
		rt.recorder = p.recorder
		rt.Proxy = func(r *http.Request) (*url.URL, error) {
			if youtubeHost(r) {
				return p.Proxy(r)
			}
			return http.ProxyFromEnvironment(r)
		}
	}
	return rt
}

func splitProxyList(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}

	parts := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ';' || unicode.IsSpace(r)
	})

	out := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		out = append(out, part)
	}
	return out
}

// NewTransport owns its connection pool and uses the process proxy settings
// unless the caller supplies a provider-specific proxy policy.
func NewTransport() *http.Transport {
	return &http.Transport{
		Proxy:             http.ProxyFromEnvironment,
		DialContext:       (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2: true, MaxIdleConns: 100, IdleConnTimeout: 90 * time.Second,
		TLSHandshakeTimeout: 10 * time.Second, ExpectContinueTimeout: time.Second,
	}
}

// The internal metadata POST shares a client with proxied API and web calls.
// Keep its route fixed before dispatch, independently of the response.
func directPlayerMetadata(r *http.Request) bool {
	return r.Method == http.MethodPost && r.URL.Scheme == "https" &&
		r.URL.Host == "www.youtube.com" && r.URL.Path == "/youtubei/v1/player"
}

// NewYouTubeHTTPClient creates an independent transport. Only clients built
// from the same pool share a round-robin cursor. A nil pool connects directly.
func (p *ProxyPool) NewYouTubeHTTPClient(timeout time.Duration) *http.Client {
	var recorder *metrics.Recorder
	if p != nil {
		recorder = p.recorder
	}
	transport := NewTransport()
	transport.Proxy = nil
	client := &http.Client{Transport: transport, Timeout: timeout}
	if p.Len() > 0 {
		transport.Proxy = func(r *http.Request) (*url.URL, error) {
			if directPlayerMetadata(r) {
				recorder.ObserveProxyEvent(youtubeProxyScope, "select_direct_player", nil)
				return nil, nil
			}
			return p.Proxy(r)
		}
		transport.MaxIdleConns = 128
		transport.MaxIdleConnsPerHost = 32
		client.Transport = &observedRoundTripper{Transport: transport, recorder: recorder}
	}
	recorder.ObserveProxyEvent(youtubeProxyScope, "transport_init", nil)
	return client
}

type observedRoundTripper struct {
	*http.Transport
	recorder *metrics.Recorder
	shared   bool
}

func (rt *observedRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := rt.Transport.RoundTrip(req)
	if rt.recorder == nil || (rt.shared && !youtubeHost(req)) || (!rt.shared && directPlayerMetadata(req)) {
		return resp, err
	}
	if err != nil {
		rt.recorder.ObserveProxyError(youtubeProxyScope, "request", classifyRequestError(err))
	} else if rt.shared && resp.StatusCode >= 400 {
		kind := "http_4xx"
		if resp.StatusCode >= 500 {
			kind = "http_5xx"
		}
		rt.recorder.ObserveProxyError(youtubeProxyScope, "upstream", kind)
	}
	return resp, err
}

func classifyRequestError(err error) string {
	if err == nil {
		return "unknown"
	}

	var netErr net.Error
	if stdErrors.As(err, &netErr) && netErr.Timeout() {
		return "timeout"
	}

	var dnsErr *net.DNSError
	if stdErrors.As(err, &dnsErr) {
		return "dns"
	}

	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "proxyconnect"),
		strings.Contains(msg, "proxy"),
		strings.Contains(msg, "http: server gave http response to https client"):
		return "proxy_connect"
	case strings.Contains(msg, "407"),
		strings.Contains(msg, "authentication"):
		return "auth"
	case strings.Contains(msg, "connection refused"):
		return "refused"
	case strings.Contains(msg, "connection reset"):
		return "reset"
	case strings.Contains(msg, "no route to host"):
		return "unreachable"
	default:
		return "other"
	}
}

package netproxy

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestYouTubeTransportsUseOnlyTheirConfiguredPool(t *testing.T) {
	if _, err := NewProxyPool("http://user:secret@proxy:bad", nil); err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatalf("expected redacted proxy error, got %v", err)
	}
	server := func(name string) string {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, name)
		}))
		t.Cleanup(s.Close)
		return s.URL
	}
	origin, first, second := server("direct"), server("first"), server("second")
	t.Setenv("YOUTUBE_PROXY_URLS", second)
	pool, err := NewProxyPool(first+","+second, nil)
	if err != nil {
		t.Fatal(err)
	}
	proxied := pool.NewYouTubeHTTPClient(time.Second)
	empty, err := NewProxyPool("", nil)
	if err != nil {
		t.Fatal(err)
	}
	direct := empty.NewYouTubeHTTPClient(time.Second)
	for _, tc := range []struct {
		client *http.Client
		want   string
	}{{proxied, "first"}, {direct, "direct"}, {proxied, "second"}} {
		resp, err := tc.client.Get(origin)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || string(body) != tc.want {
			t.Fatalf("got %q, %v; want %q", body, err, tc.want)
		}
	}
}

func TestNewProxyPool_AllowsArbitraryProxyCount(t *testing.T) {
	raw := `
		http://10.0.0.1:8080,
		http://10.0.0.2:8080;
		http://10.0.0.3:8080
		http://10.0.0.4:8080
		http://10.0.0.5:8080
		http://10.0.0.6:8080
		http://10.0.0.7:8080
	`

	pool, err := NewProxyPool(raw, nil)
	if err != nil {
		t.Fatalf("expected proxy pool to parse, got error: %v", err)
	}
	if pool == nil {
		t.Fatal("expected proxy pool")
	}
	if pool.Len() != 7 {
		t.Fatalf("expected 7 proxies, got %d", pool.Len())
	}
}

func TestProxyPool_RoundRobin(t *testing.T) {
	pool, err := NewProxyPool("http://a:1,http://b:2,http://c:3", nil)
	if err != nil {
		t.Fatalf("build pool: %v", err)
	}

	req, err := http.NewRequest(http.MethodGet, "https://www.youtube.com", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}

	expectedHosts := []string{"a:1", "b:2", "c:3", "a:1", "b:2", "c:3"}
	for i, host := range expectedHosts {
		u, err := pool.Proxy(req)
		if err != nil {
			t.Fatalf("proxy selection %d failed: %v", i, err)
		}
		if u == nil {
			t.Fatalf("proxy selection %d returned nil", i)
		}
		if u.Host != host {
			t.Fatalf("proxy selection %d expected %s, got %s", i, host, u.Host)
		}
	}
}

func TestOnlyInternalPlayerMetadataStaysDirect(t *testing.T) {
	pool, err := NewProxyPool("http://first,http://second", nil)
	if err != nil {
		t.Fatal(err)
	}
	client := pool.NewYouTubeHTTPClient(time.Second)
	transport := client.Transport.(*observedRoundTripper)
	for _, tc := range []struct{ method, target, want string }{
		{"GET", "https://www.googleapis.com/youtube/v3/playlistItems", "first"},
		{"POST", "https://www.youtube.com/youtubei/v1/player", ""},
		{"POST", "https://www.youtube.com/youtubei/v1/player?prettyPrint=false", ""},
		{"GET", "https://www.youtube.com/watch", "second"},
		{"POST", "https://www.youtube.com/youtubei/v1/browse", "first"},
		{"POST", "https://example.org/youtubei/v1/player", "second"},
		{"GET", "https://www.youtube.com/youtubei/v1/player", "first"},
		{"POST", "https://www.youtube.com/api/lounge", "second"},
	} {
		r, err := http.NewRequest(tc.method, tc.target, nil)
		if err != nil {
			t.Fatal(err)
		}
		proxy, err := transport.Proxy(r)
		if err != nil {
			t.Fatal(err)
		}
		var got string
		if proxy != nil {
			got = proxy.Host
		}
		if got != tc.want {
			t.Fatalf("%s %s: proxy %q, want %q", tc.method, tc.target, got, tc.want)
		}
	}
}

func TestSharedProxyRouting(t *testing.T) {
	pool, err := NewProxyPool("http://first,http://second", nil)
	if err != nil {
		t.Fatal(err)
	}
	transport := pool.NewSharedTransport()
	for _, host := range []string{"i.ytimg.com", "yt3.ggpht.com", "yt3.googleusercontent.com", "YouTube.com.", "youtube.googleapis.com"} {
		r, err := http.NewRequest("GET", "https://"+host, nil)
		if err != nil {
			t.Fatal(err)
		}
		if p, err := transport.Proxy(r); err != nil || p == nil || (p.Host != "first" && p.Host != "second") {
			t.Fatalf("unproxied %s", host)
		}
	}
	for _, host := range []string{"notyoutube.com", "youtube.com.example.org", "podcast.example.org", "rr1.googlevideo.com", "doc-1.docs.googleusercontent.com"} {
		r, _ := http.NewRequest("GET", "https://"+host, nil)
		want, _ := http.ProxyFromEnvironment(r)
		if got, _ := transport.Proxy(r); fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf("unexpected routing for %s", host)
		}
	}
}

func TestNewProxyPool_EmptyInput(t *testing.T) {
	pool, err := NewProxyPool(" \n\t ", nil)
	if err != nil {
		t.Fatalf("expected no error, got: %v", err)
	}
	if pool != nil {
		t.Fatal("expected nil pool when proxy list is empty")
	}
}

package core

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/cufee/feedlr-yt/internal/netproxy"
)

func TestMetadataAuthenticatesHTTPSProxyTunnel(t *testing.T) {
	// The production proxy rejects lowercase "basic" on CONNECT with 407.
	want := "Basic " + base64.StdEncoding.EncodeToString([]byte("test:test"))
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect || r.Header.Get("Proxy-Authorization") != want {
			t.Error("expected CONNECT with canonical Basic proxy authorization")
		}
		w.WriteHeader(http.StatusProxyAuthRequired)
	}))
	defer proxy.Close()
	pool, err := netproxy.NewProxyPool("http://test:test@"+proxy.Listener.Addr().String(), nil)
	if err != nil {
		t.Fatal(err)
	}
	c := NewClient(pool)
	req := c.metadataRequest("channel", "UCYO_jab_esuFRV4b17AJtAw")
	req["config"].(map[string]string)["auth_base_url"] = "https://example.invalid"
	_, err = call[Channel](t.Context(), c, req)
	var failure *Error
	if !errors.As(err, &failure) || failure.Status == nil || *failure.Status != http.StatusProxyAuthRequired || failure.Retryable() {
		t.Fatalf("expected a non-retryable 407 with a single proxy, got %v", err)
	}
}

func TestMetadataKeepsPlayerDirectAfterProxiedBrowse(t *testing.T) {
	const channel = "UCYO_jab_esuFRV4b17AJtAw"
	var players, browse, pages, watch atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			t.Error("expected anonymous request")
		}
		switch r.URL.Path {
		case "/youtubei/v1/visitor_id":
			fmt.Fprint(w, `{"responseContext":{"visitorData":"test-visitor"}}`)
		case "/youtubei/v1/player":
			players.Add(1)
			fmt.Fprint(w, `{"playabilityStatus":{"status":"OK"},"videoDetails":{"title":"Example","videoId":"abcdefghijk"},"streamingData":{"hlsManifestUrl":"https://example.invalid/master"}}`)
		default:
			t.Errorf("unexpected direct request: %s", r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer origin.Close()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/youtubei/v1/browse":
			browse.Add(1)
		case "/channel/" + channel:
			pages.Add(1)
		case "/watch":
			watch.Add(1)
		default:
			t.Errorf("unexpected proxied request: %s", r.URL.Path)
		}
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer proxy.Close()
	pool, err := netproxy.NewProxyPool(proxy.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	c := NewClient(pool)
	for _, req := range []map[string]any{c.metadataRequest("channel", channel), c.metadataRequest("video", "abcdefghijk")} {
		req["config"].(map[string]string)["auth_base_url"] = origin.URL
		_, err := call[any](t.Context(), c, req)
		var failure *Error
		if !errors.As(err, &failure) || failure.Status == nil || *failure.Status != http.StatusBadGateway {
			t.Fatalf("%s lost proxy failure: %v", req["type"], err)
		}
	}
	if _, err := c.Player(t.Context(), "abcdefghijk", origin.URL); err != nil {
		t.Fatal(err)
	}
	if players.Load() != 2 || browse.Load() == 0 || pages.Load() == 0 || watch.Load() == 0 {
		t.Fatalf("direct player=%d; proxied browse=%d channel=%d watch=%d", players.Load(), browse.Load(), pages.Load(), watch.Load())
	}
}

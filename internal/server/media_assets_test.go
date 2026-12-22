package server

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aarondl/null/v9"
	"github.com/cufee/feedlr-yt/internal/database"
	"github.com/cufee/feedlr-yt/internal/database/models"
	"github.com/cufee/feedlr-yt/internal/logic"
	"github.com/cufee/feedlr-yt/internal/metrics"
	"github.com/cufee/feedlr-yt/internal/netproxy"
	"github.com/cufee/feedlr-yt/internal/server/webapi"
	"github.com/cufee/feedlr-yt/internal/sessions"
	"go.laravel.com/auth"
	"go.laravel.com/routing"
	"go.laravel.com/web"
)

type mediaAssetDB struct {
	database.Client
	enclosure, artwork string
}

func (db mediaAssetDB) GetVideoByID(context.Context, string, ...string) (*models.Video, error) {
	return &models.Video{ID: "pe_episode", Type: "podcast_episode", MediaURL: null.StringFrom(db.enclosure)}, nil
}
func (db mediaAssetDB) GetChannel(context.Context, string, ...string) (*models.Channel, error) {
	return &models.Channel{Thumbnail: db.artwork}, nil
}

type tvArtworkDB struct{ database.Client }

func (tvArtworkDB) GetSessionReadOnly(_ context.Context, id string) (*models.Session, error) {
	return &models.Session{ID: id, UserID: null.StringFrom(id), ExpiresAt: time.Now().Add(time.Hour)}, nil
}

func (tvArtworkDB) GetUserViews(_ context.Context, user string, ids ...string) ([]*models.View, error) {
	if user == "viewer" && len(ids) == 1 && ids[0] == "abcdefghijk" {
		return []*models.View{{VideoID: ids[0], Progress: 35}}, nil
	}
	return nil, nil
}

func TestUncachedTVArtworkIsPrivateToViewer(t *testing.T) {
	client := &chapterTestThumbnailClient{}
	m := &Media{db: tvArtworkDB{}, thumbnailClient: client}
	sc, err := sessions.New(m.db, nil)
	if err != nil {
		t.Fatal(err)
	}
	api := webapi.New(&logic.Library{DB: m.db}, sc, nil, nil, nil)
	route := routing.New()
	m.Register(route.Middleware(auth.Via(api.Identify).Optional()))
	handler, err := route.Handler()
	if err != nil {
		t.Fatal(err)
	}
	for user, want := range map[string]int{"viewer": 200, "other": 404, "": 401} {
		req := httptest.NewRequest("GET", "/api/videos/abcdefghijk/history-thumbnail", nil)
		if user != "" {
			req.AddCookie(&http.Cookie{Name: "session_id", Value: user})
		}
		res := mediaRequest(&web.Kernel{Handler: handler}, req)
		res.Body.Close()
		if res.StatusCode != want || (want == 200 && res.Header.Get("Cache-Control") != "private, no-store") {
			t.Fatalf("viewer %q: %d %v", user, res.StatusCode, res.Header)
		}
	}
	if len(client.urls) != 1 || client.urls[0] != "https://i.ytimg.com/vi/abcdefghijk/hqdefault.jpg" {
		t.Fatalf("unexpected image requests: %v", client.urls)
	}
}

func TestChannelArtworkRedirectUsesYouTubeProxy(t *testing.T) {
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect || r.Host != "i.ytimg.com:443" {
			t.Errorf("unexpected proxy request: %s %s", r.Method, r.Host)
		}
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer proxy.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://i.ytimg.com/avatar", http.StatusFound)
	}))
	defer origin.Close()
	recorder := metrics.New()
	pool, err := netproxy.NewProxyPool(proxy.URL, recorder)
	if err != nil {
		t.Fatal(err)
	}
	m := NewMedia(mediaAssetDB{artwork: origin.URL}, nil, recorder, pool)
	defer m.Close()
	response := mediaRequest(mediaTestApp(t, m, ""), httptest.NewRequest("GET", "/thumb/channel/creator", nil))
	response.Body.Close()
	if response.StatusCode != http.StatusBadGateway {
		t.Fatalf("unexpected artwork status: %d", response.StatusCode)
	}
	w := httptest.NewRecorder()
	recorder.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	if !strings.Contains(w.Body.String(), `event="select_proxy"`) || !strings.Contains(w.Body.String(), `feedlr_proxy_errors_total{`) {
		t.Fatal("expected proxy selection and transport failure")
	}
}

func TestMediaAssetsPreserveImageHEADAndCacheHeaders(t *testing.T) {
	image := []byte("image fixture bytes")
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(image)
	}))
	defer upstream.Close()
	app := mediaTestApp(t, &Media{db: mediaAssetDB{artwork: upstream.URL}, http: upstream.Client()}, "")
	for _, method := range []string{"GET", "HEAD"} {
		response := mediaRequest(app, httptest.NewRequest(method, "/thumb/channel/creator", nil))
		data, _ := io.ReadAll(response.Body)
		response.Body.Close()
		if response.StatusCode != 200 || response.Header.Get("Content-Type") != "image/jpeg" || response.ContentLength != int64(len(image)) {
			t.Fatalf("%s image headers: %d, %v", method, response.StatusCode, response.Header)
		}
		if method == "HEAD" && len(data) != 0 {
			t.Fatal("HEAD returned an image body")
		}
		if response.Header.Get("Cache-Control") != thumbnailCacheControl || response.Header.Get("CDN-Cache-Control") != thumbnailEdgeCacheControl || response.Header.Get("Cloudflare-CDN-Cache-Control") != thumbnailEdgeCacheControl {
			t.Fatalf("%s lost thumbnail cache headers: %v", method, response.Header)
		}
	}
}

func TestPodcastEnclosureRedirectPreservesMediaNavigation(t *testing.T) {
	app := mediaTestApp(t, &Media{db: mediaAssetDB{enclosure: "https://audio.example.test/episode.mp3"}}, "")
	for _, method := range []string{"GET", "HEAD"} {
		request := httptest.NewRequest(method, "/media/stream/pe_episode", nil)
		request.Header.Set("Range", "bytes=10-20")
		response := mediaRequest(app, request)
		response.Body.Close()
		if response.StatusCode != 302 || response.Header.Get("Location") != "https://audio.example.test/episode.mp3" || !strings.Contains(response.Header.Get("Cache-Control"), "max-age=300") {
			t.Fatalf("%s enclosure response: %d %v", method, response.StatusCode, response.Header)
		}
	}
}

package sponsorblock

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
)

func TestClientIsolation(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("videoID") != "a&b" || !slices.Equal(q["category"], []string{"sponsor", "selfpromo", "interaction"}) {
			t.Errorf("unexpected query: %v", q)
		}
		fmt.Fprintf(w, `[{"UUID":%q}]`, r.URL.Path)
	}))
	defer server.Close()
	a := NewClient(" "+server.URL+"/first/ ", server.Client().Transport)
	b := NewClient(server.URL+"/second", server.Client().Transport)
	if NewClient("  ", nil) != nil {
		t.Fatal("empty URL should disable SponsorBlock")
	}
	for client, want := range map[*Client]string{a: "/first/skipSegments/", b: "/second/skipSegments/"} {
		segments, err := client.GetVideoSegmentsContext(t.Context(), "a&b")
		if err != nil || len(segments) != 1 || segments[0].UUID != want {
			t.Fatalf("got %v, %v; want %q", segments, err, want)
		}
	}
}

func TestMissingSegmentsAndCancellation(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	client := NewClient(server.URL, server.Client().Transport)
	segments, err := client.GetVideoSegmentsContext(t.Context(), "missing", Intro)
	if err != nil || len(segments) != 0 {
		t.Fatalf("404 returned %v, %v", segments, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := client.GetVideoSegmentsContext(ctx, "missing"); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation, got %v", err)
	}
}

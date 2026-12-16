package youtube

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/cufee/feedlr-yt/tests/mock"
)

const testPageChannelID = "UCYO_jab_esuFRV4b17AJtAw"

func TestGetChannelPageUsesPublicPage(t *testing.T) {
	c := &Client{http: &http.Client{Transport: mock.Transport(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodGet || r.URL.Host != "www.youtube.com" || r.URL.Path != "/channel/"+testPageChannelID || r.URL.Query().Get("key") != "" || r.Header.Get("Authorization") != "" {
			t.Fatalf("unexpected channel request: %s %s", r.Method, r.URL)
		}
		body := `<script>var ytInitialData = {"metadata":{"channelMetadataRenderer":{"externalId":"` + testPageChannelID + `","title":"A & B","description":"Line one\nLine two","avatar":{"thumbnails":[{"url":"//example.com/avatar"}]}}}}; anotherFunction();</script>`
		return mock.Response(200, body), nil
	})}}
	channel, err := c.GetChannelPage(t.Context(), testPageChannelID)
	if err != nil {
		t.Fatal(err)
	}
	if channel.Title != "A & B" || channel.Description != "Line one\nLine two" || channel.Thumbnail != "https://example.com/avatar" {
		t.Fatalf("unexpected metadata: %+v", channel)
	}
}

func TestChannelUploadsPlaylistID(t *testing.T) {
	if got, err := ChannelUploadsPlaylistID("UCBR8-60-B28hp2BmDPdntcQ"); err != nil || got != "UUBR8-60-B28hp2BmDPdntcQ" {
		t.Fatalf("uploads playlist: %q, %v", got, err)
	}
	for _, id := range []string{"UUYO_jab_esuFRV4b17AJtAw", "UC123", testPageChannelID + "x", "UCYO/jab/esuFRV4b17AJtAw"} {
		if _, err := ChannelUploadsPlaylistID(id); err == nil {
			t.Errorf("accepted invalid channel %q", id)
		}
	}
}

func TestParseChannelPageRejectsUnavailableAndMismatchedPages(t *testing.T) {
	for _, body := range []string{
		`<html>Before you continue to YouTube</html>`,
		`<script>var ytInitialData = {broken JSON};</script>`,
		`<script>var ytInitialData = {"metadata":{"channelMetadataRenderer":{"externalId":"another-channel","title":"Wrong channel"}}};</script>`,
	} {
		if _, err := parseChannelPage(strings.NewReader(body), testPageChannelID); err == nil {
			t.Fatalf("accepted invalid page: %s", body)
		}
	}
	body := `<script>window["ytInitialData"] = {"metadata":{"channelMetadataRenderer":{"externalId":"` + testPageChannelID + `","title":"Channel without description"}}};</script>`
	if _, err := parseChannelPage(strings.NewReader(body), testPageChannelID); err != nil {
		t.Fatal(err)
	}
}

func TestGetChannelPageErrors(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusTooManyRequests} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			c := &Client{http: &http.Client{Transport: mock.Transport(func(r *http.Request) (*http.Response, error) {
				return mock.Response(status, `<script>ytInitialData = {"metadata":{"channelMetadataRenderer":{"externalId":"`+testPageChannelID+`","title":"Channel"}}};</script>`), nil
			})}}
			if _, err := c.GetChannelPage(t.Context(), testPageChannelID); err == nil {
				t.Fatal("expected HTTP error")
			}
		})
	}
	c := &Client{http: &http.Client{Transport: mock.Transport(func(r *http.Request) (*http.Response, error) {
		if r.Context().Err() == nil {
			t.Fatal("unexpected request")
		}
		return nil, r.Context().Err()
	})}}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := c.GetChannelPage(ctx, testPageChannelID); !errors.Is(err, context.Canceled) {
		t.Fatal("expected cancellation")
	}
	if _, err := c.GetChannelPage(t.Context(), "../../bad"); err == nil {
		t.Fatal("expected invalid ID error")
	}
}

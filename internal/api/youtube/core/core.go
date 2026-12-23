// Package core calls youtube-tv-core's public player and metadata APIs.
package core

/*
#cgo CFLAGS: -I${SRCDIR}/../../../../third_party/youtube-tv-core/core/include
#cgo darwin LDFLAGS: ${SRCDIR}/../../../../third_party/youtube-tv-core/core/target/release/libyoutube_tv_core.dylib -Wl,-rpath,${SRCDIR}/../../../../third_party/youtube-tv-core/core/target/release -framework Security -framework CoreFoundation
#cgo linux LDFLAGS: ${SRCDIR}/../../../../third_party/youtube-tv-core/core/target/release/libyoutube_tv_core.a -ldl -lpthread -lm
#include <stdlib.h>
#include "youtube_tv_core.h"
*/
import "C"

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
	"unsafe"

	"github.com/cufee/feedlr-yt/internal/netproxy"
)

// Error is a stable failure returned by the core.
type Error struct {
	Code           string `json:"code"`
	Status         *int   `json:"status"`
	alternateProxy bool
}

// Only report stable fields. Provider messages can contain request URLs.
func (e *Error) Error() string { return "youtube core: " + e.Code }

func (e *Error) Retryable(attempt int) bool {
	if e.Status == nil {
		return e.Code == "network" || (e.Code == "invalid_response" && attempt == 1)
	}
	switch *e.Status {
	case 407:
		// The production proxy can reject consecutive tunnels with valid credentials.
		return attempt <= 2 || e.alternateProxy
	case 403, 429:
		return e.alternateProxy
	default:
		return *e.Status >= 500
	}
}

// Client bounds in-flight network calls. A canceled caller
// cannot interrupt a synchronous call, which holds its slot until it exits.
type Client struct {
	calls   chan struct{}
	proxies *netproxy.ProxyPool
}

func NewClient(proxies *netproxy.ProxyPool) *Client {
	return &Client{calls: make(chan struct{}, 10), proxies: proxies}
}

// Player resolves one video anonymously. baseURL is intended for loopback tests and is empty in
// production. The returned JSON is the public player response, including direct formats and the
// media request headers.
func (c *Client) Player(ctx context.Context, videoID, baseURL string) (json.RawMessage, error) {
	// Every Feedlr replica must be able to fetch the original YouTube master.
	// A delivery URL on the resolving process's loopback interface cannot be shared.
	request := map[string]any{"type": "player", "video_id": videoID, "signed_in": false, "delivery": false}
	if baseURL != "" {
		request["config"] = map[string]any{"auth_base_url": baseURL}
	}
	return call[json.RawMessage](ctx, c, request)
}

func call[T any](ctx context.Context, c *Client, request map[string]any) (T, error) {
	var zero T
	type result struct {
		data T
		err  error
	}
	select {
	case c.calls <- struct{}{}:
	case <-ctx.Done():
		return zero, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		<-c.calls
		return zero, err
	}
	proxied := request["type"] != "player" && c.proxies.Len() > 0
	alternateProxy := proxied && c.proxies.Len() > 1
	if deadline, ok := ctx.Deadline(); ok {
		budget := time.Until(deadline)
		if alternateProxy {
			budget /= 2
		}
		if proxied {
			// Even a single endpoint can recover on a fresh tunnel.
			budget = min(budget, 5*time.Second)
		}
		request["timeout_ms"] = max(1, budget.Milliseconds())
	}
	done := make(chan result, 1)
	go func() {
		defer func() { <-c.calls }()
		data, err := invoke[T](request)
		if failure, ok := err.(*Error); ok {
			failure.alternateProxy = alternateProxy
		}
		done <- result{data, err}
	}()

	select {
	case <-ctx.Done():
		return zero, ctx.Err()
	case result := <-done:
		return result.data, result.err
	}
}

func invoke[T any](request map[string]any) (T, error) {
	var response struct {
		OK     bool   `json:"ok"`
		Result T      `json:"result"`
		Error  *Error `json:"error"`
	}
	encoded, err := json.Marshal(request)
	if err != nil {
		return response.Result, err
	}
	input := C.CString(string(encoded))
	defer C.free(unsafe.Pointer(input))
	var output *C.char
	if request["type"] == "player" {
		output = C.yttv_player_call(input)
	} else {
		output = C.yttv_control_call(input)
	}
	if output == nil {
		return response.Result, fmt.Errorf("youtube core returned no response")
	}
	defer C.yttv_string_free(output)
	if err := json.Unmarshal([]byte(C.GoString(output)), &response); err != nil {
		return response.Result, err
	}
	if !response.OK {
		if response.Error != nil {
			return response.Result, response.Error
		}
		return response.Result, fmt.Errorf("youtube core refused the request")
	}
	return response.Result, nil
}

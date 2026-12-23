// Package core calls youtube-tv-core's public player API.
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
	"unsafe"
)

// Error is a stable failure returned by the core.
type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Status  *int   `json:"status"`
}

func (e *Error) Error() string { return e.Message }

type answer struct {
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result"`
	Error  *Error          `json:"error"`
}

// Client bounds actual C calls per playback service. A canceled caller
// cannot interrupt a synchronous call, which holds its slot until it exits.
type Client struct {
	calls chan struct{}
}

func NewClient() *Client {
	return &Client{calls: make(chan struct{}, 10)}
}

// Player resolves one video anonymously. baseURL is intended for loopback tests and is empty in
// production. The returned JSON is the public player response, including direct formats and the
// media request headers.
func (c *Client) Player(ctx context.Context, videoID, baseURL string) (json.RawMessage, error) {
	request := map[string]any{"type": "player", "video_id": videoID}
	if baseURL != "" {
		request["config"] = map[string]any{"auth_base_url": baseURL}
	}
	encoded, err := json.Marshal(request)
	if err != nil {
		return nil, err
	}

	type result struct {
		data json.RawMessage
		err  error
	}
	done := make(chan result, 1)
	select {
	case c.calls <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	go func() {
		defer func() { <-c.calls }()
		input := C.CString(string(encoded))
		defer C.free(unsafe.Pointer(input))
		output := C.yttv_player_call(input)
		if output == nil {
			done <- result{err: fmt.Errorf("youtube core returned no response")}
			return
		}
		defer C.yttv_string_free(output)
		var response answer
		if err := json.Unmarshal([]byte(C.GoString(output)), &response); err != nil {
			done <- result{err: err}
			return
		}
		if !response.OK {
			if response.Error != nil {
				done <- result{err: response.Error}
			} else {
				done <- result{err: fmt.Errorf("youtube core refused the request")}
			}
			return
		}
		done <- result{data: response.Result}
	}()

	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case result := <-done:
		return result.data, result.err
	}
}

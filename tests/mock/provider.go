package mock

import (
	"io"
	"net/http"
	"strings"
)

// Transport answers provider requests in-process, including redirects handled by http.Client.
type Transport func(*http.Request) (*http.Response, error)

func (f Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		defer req.Body.Close()
	}
	resp, err := f(req)
	if resp != nil {
		resp.Request = req
	}
	return resp, err
}

func Response(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}

// Stall waits for the client's deadline or cancellation without touching the network.
func Stall(r *http.Request) (*http.Response, error) {
	<-r.Context().Done()
	return nil, r.Context().Err()
}

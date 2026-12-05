// Package download provides the HTTPS transport used for public release assets.
package download

import (
	"errors"
	"net/http"
	"time"
)

type httpsTransport struct{ base http.RoundTripper }

func (t httpsTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != "https" {
		return nil, errors.New("download requires HTTPS")
	}
	return t.transport().RoundTrip(req)
}

func (t httpsTransport) transport() http.RoundTripper {
	if t.base != nil {
		return t.base
	}
	return http.DefaultTransport
}

func (t httpsTransport) CloseIdleConnections() {
	if closer, ok := t.transport().(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

func Client(timeout time.Duration, base http.RoundTripper) *http.Client {
	return &http.Client{Timeout: timeout, Transport: httpsTransport{base}}
}

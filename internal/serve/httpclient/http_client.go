package httpclient

import (
	"net/http"
	"net/url"
	"time"

	"github.com/stellar/go-stellar-sdk/clients/horizonclient"
)

type HTTPClientInterface interface {
	Do(*http.Request) (*http.Response, error)
	Get(url string) (resp *http.Response, err error)
	PostForm(url string, data url.Values) (resp *http.Response, err error)
}

const (
	TimeoutClientInSeconds = 40
	MaxResponseHeaderBytes = 32 << 10
)

// defaultTransport is built once so every DefaultClient shares one connection pool.
var defaultTransport = func() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.MaxResponseHeaderBytes = MaxResponseHeaderBytes
	return t
}()

// noKeepAliveTransport is defaultTransport without connection reuse, for hosts the caller picks.
var noKeepAliveTransport = func() *http.Transport {
	t := defaultTransport.Clone()
	t.DisableKeepAlives = true
	// Closes connections whose dial finished after their request gave up; HTTP/2 would keep them for 90 s.
	t.IdleConnTimeout = time.Second
	return t
}()

// DefaultClient returns a default HTTP client with a timeout and a response header size limit.
func DefaultClient() HTTPClientInterface {
	return &http.Client{Timeout: TimeoutClientInSeconds * time.Second, Transport: defaultTransport}
}

// NoKeepAliveClient returns a DefaultClient that closes its connection after every request.
func NoKeepAliveClient() HTTPClientInterface {
	return &http.Client{Timeout: TimeoutClientInSeconds * time.Second, Transport: noKeepAliveTransport}
}

var (
	_ HTTPClientInterface = DefaultClient()
	_ horizonclient.HTTP  = DefaultClient()
)

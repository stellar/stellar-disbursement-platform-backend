package httpclient

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// withTestCert clones transport with a TLS config that trusts only server's certificate.
func withTestCert(transport *http.Transport, server *httptest.Server) *http.Client {
	pool := x509.NewCertPool()
	pool.AddCert(server.Certificate())
	clone := transport.Clone()
	clone.TLSClientConfig = &tls.Config{RootCAs: pool}
	return &http.Client{Transport: clone, Timeout: 10 * time.Second}
}

// newTestServer starts an HTTP/1.1 or HTTP/2 (TLS) test server and counts the connections it accepts.
func newTestServer(t *testing.T, h2 bool, handler http.HandlerFunc) (*httptest.Server, *atomic.Int32) {
	var conns atomic.Int32
	server := httptest.NewUnstartedServer(handler)
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			conns.Add(1)
		}
	}
	if h2 {
		server.EnableHTTP2 = true
		server.StartTLS()
	} else {
		server.Start()
	}
	t.Cleanup(server.Close)
	return server, &conns
}

func Test_DefaultClient(t *testing.T) {
	client, ok := DefaultClient().(*http.Client)
	require.True(t, ok)
	assert.Equal(t, TimeoutClientInSeconds*time.Second, client.Timeout)

	transport, ok := client.Transport.(*http.Transport)
	require.True(t, ok)
	assert.EqualValues(t, MaxResponseHeaderBytes, transport.MaxResponseHeaderBytes)
	assert.NotNil(t, transport.Proxy, "the transport must keep http.DefaultTransport's settings")

	other, ok := DefaultClient().(*http.Client)
	require.True(t, ok)
	assert.Same(t, transport, other.Transport, "every DefaultClient must share one connection pool")
}

func Test_DefaultClient_responseHeaderLimit(t *testing.T) {
	withHeaders := func(headers int) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			for i := range headers {
				w.Header().Set(fmt.Sprintf("X-Test-%d", i), "v")
			}
			w.WriteHeader(http.StatusOK)
		}
	}

	t.Run("accepts headers under the limit", func(t *testing.T) {
		server, _ := newTestServer(t, false, withHeaders(100))
		resp, err := DefaultClient().Get(server.URL)
		require.NoError(t, err)
		defer resp.Body.Close()
		assert.Equal(t, http.StatusOK, resp.StatusCode)
	})

	t.Run("rejects headers over the limit", func(t *testing.T) {
		server, _ := newTestServer(t, false, withHeaders(5000))
		_, err := DefaultClient().Get(server.URL)
		assert.ErrorContains(t, err, "server response headers exceeded")
	})

	t.Run("rejects headers over the limit over HTTP/2", func(t *testing.T) {
		server, _ := newTestServer(t, true, withHeaders(5000))
		_, err := withTestCert(defaultTransport, server).Get(server.URL)
		require.Error(t, err)
		assert.Regexp(t, "PROTOCOL_ERROR|header list larger than advertised limit", err.Error())
	})
}

func Test_NoKeepAliveClient(t *testing.T) {
	client, ok := NoKeepAliveClient().(*http.Client)
	require.True(t, ok)
	assert.Equal(t, TimeoutClientInSeconds*time.Second, client.Timeout)

	transport, ok := client.Transport.(*http.Transport)
	require.True(t, ok)
	assert.True(t, transport.DisableKeepAlives)
	assert.Equal(t, time.Second, transport.IdleConnTimeout)
	assert.EqualValues(t, MaxResponseHeaderBytes, transport.MaxResponseHeaderBytes)
	assert.NotNil(t, transport.Proxy, "the transport must keep http.DefaultTransport's settings")
	assert.NotSame(t, defaultTransport, transport, "it must not share DefaultClient's connection pool")
	assert.False(t, defaultTransport.DisableKeepAlives, "DefaultClient must keep reusing connections")

	other, ok := NoKeepAliveClient().(*http.Client)
	require.True(t, ok)
	assert.Same(t, transport, other.Transport)
}

func Test_NoKeepAliveClient_opensNewConnectionPerRequest(t *testing.T) {
	replyOK := func(t *testing.T) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			_, err := w.Write([]byte("ok"))
			assert.NoError(t, err)
		}
	}
	getTwice := func(t *testing.T, client HTTPClientInterface, url string, wantProtoMajor int) {
		t.Helper()
		for range 2 {
			resp, err := client.Get(url)
			require.NoError(t, err)
			_, err = io.ReadAll(resp.Body)
			require.NoError(t, err)
			resp.Body.Close()
			assert.Equal(t, wantProtoMajor, resp.ProtoMajor)
		}
	}

	t.Run("HTTP/1.1", func(t *testing.T) {
		server, conns := newTestServer(t, false, replyOK(t))
		getTwice(t, NoKeepAliveClient(), server.URL, 1)
		assert.Equal(t, int32(2), conns.Load())
	})

	t.Run("HTTP/2", func(t *testing.T) {
		server, conns := newTestServer(t, true, replyOK(t))
		getTwice(t, withTestCert(noKeepAliveTransport, server), server.URL, 2)
		assert.Equal(t, int32(2), conns.Load())
	})

	t.Run("DefaultClient still reuses its connection", func(t *testing.T) {
		server, conns := newTestServer(t, false, replyOK(t))
		getTwice(t, DefaultClient(), server.URL, 1)
		assert.Equal(t, int32(1), conns.Load())
	})
}

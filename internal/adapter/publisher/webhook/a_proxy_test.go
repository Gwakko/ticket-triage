package webhook_test

// This file sorts first on purpose: net/http reads the proxy variables once per process, at the
// first request of a transport that asks for them. The test must set them before any other test
// of the package makes a request.

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

// Covers: EC-148
func TestSend_ProxyVariablesAreIgnored(t *testing.T) {
	target, got := receiver(t, 200)
	var proxied atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		proxied.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	t.Cleanup(proxy.Close)
	t.Setenv("HTTP_PROXY", proxy.URL)
	t.Setenv("HTTPS_PROXY", proxy.URL)
	t.Setenv("http_proxy", proxy.URL)
	t.Setenv("https_proxy", proxy.URL)
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	_, p, err := net.SplitHostPort(target.Listener.Addr().String())
	require.NoError(t, err)
	// A name, not an address: the environment proxy would be used for it (loopback hosts bypass it).
	lookup := func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
	}
	r := newRig(t, []recipient{{id: "crm", url: "http://hooks.proxytest.example:" + p + "/h", events: classifiedOnly, private: true}}, true, lookup)
	r.addEvent(t, "ticket.classified", classified())

	r.relayOnce(t)
	res := r.dispatchOnce(t)

	require.Equal(t, 1, res.Delivered)
	require.Len(t, got.all(), 1, "the request went straight to the receiver")
	require.Zero(t, proxied.Load(), "the proxy saw nothing")
}

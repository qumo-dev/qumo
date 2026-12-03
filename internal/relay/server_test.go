package relay

import (
	"context"
	"crypto/tls"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/qumo-dev/gomoqt/moqt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newTestServer returns a Server with minimal MoQServer and MoQDialer set.
func newTestServer(addr string) *Server {
	return &Server{
		MOQServer: &moqt.Server{
			Addr:      addr,
			TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12},
		},
		MOQDialer: &moqt.Dialer{},
	}
}

func TestServer_Init_KeepsTrackMux(t *testing.T) {
	customMux := moqt.NewTrackMux(0)
	server := newTestServer("localhost:4433")
	t.Cleanup(func() { _ = server.Close() })
	server.TrackMux = customMux

	server.init()

	assert.Same(t, customMux, server.TrackMux, "Custom TrackMux should be preserved")
}

func TestServer_Init_Idempotent(t *testing.T) {
	server := newTestServer("localhost:4433")
	t.Cleanup(func() { _ = server.Close() })
	server.init()
	mux := server.TrackMux

	server.init()

	assert.Same(t, mux, server.TrackMux, "TrackMux should be the same after multiple init calls")
}

// init sets a TrackMux, and may be called from many goroutines at once. Run
// with -race.
func TestServer_Init_Concurrent(t *testing.T) {
	server := newTestServer("localhost:4433")
	t.Cleanup(func() { _ = server.Close() })

	var wg sync.WaitGroup
	for range 10 {
		wg.Go(server.init)
	}
	wg.Wait()

	assert.NotNil(t, server.TrackMux)
}

func TestServer_ListenAndServe_PanicsWithoutMOQ(t *testing.T) {
	tests := map[string]*Server{
		"no MOQServer": {},
		"no MOQDialer": {MOQServer: &moqt.Server{Addr: "localhost:4433", TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12}}},
	}
	for name, server := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Panics(t, func() { _ = server.ListenAndServe() })
		})
	}
}

func TestServer_Close_WithoutInit(t *testing.T) {
	assert.NoError(t, (&Server{}).Close())
}

func TestServer_Close_Idempotent(t *testing.T) {
	server := newTestServer("localhost:4433")
	server.init()

	require.NoError(t, server.Close(), "First Close should not error")
	require.NoError(t, server.Close(), "Second Close should not error")
}

func TestServer_Shutdown_WithoutInit(t *testing.T) {
	assert.NoError(t, (&Server{}).Shutdown(context.Background()))
}

// TestServer_MarkConnected tests server-level peer deduplication.
func TestServer_MarkConnected(t *testing.T) {
	server := newTestServer("localhost:4433")
	server.init()

	addr := "moqt://relay-a:4433"

	assert.True(t, server.markConnected(addr), "first call should return true")
	assert.False(t, server.markConnected(addr), "second call for same addr should return false")
	assert.True(t, server.markConnected("moqt://relay-b:4433"), "different addr should return true")
}

// TestServer_MarkUnconnected tests that markUnconnected removes the address so it can be re-connected.
func TestServer_MarkUnconnected(t *testing.T) {
	server := newTestServer("localhost:4433")
	server.init()

	addr := "moqt://relay-a:4433"

	require.True(t, server.markConnected(addr))
	assert.False(t, server.markConnected(addr), "should be blocked while connected")

	server.markUnconnected(addr)
	assert.True(t, server.markConnected(addr), "should be connectable again after markUnconnected")
}

// TestServer_MarkConnected_Concurrent tests that markConnected is safe for concurrent use
// and that only one caller wins for a given address.
func TestServer_MarkConnected_Concurrent(t *testing.T) {
	server := newTestServer("localhost:4433")
	server.init()

	addr := "moqt://relay-concurrent:4433"
	wins := make(chan bool, 20)

	for range 20 {
		go func() {
			wins <- server.markConnected(addr)
		}()
	}

	var trueCount int
	for range 20 {
		if <-wins {
			trueCount++
		}
	}
	assert.Equal(t, 1, trueCount, "exactly one goroutine should win the race")
}

// TestConnectPeers_DialsEveryPeer tests that every PEERS entry is dialed.
func TestConnectPeers_DialsEveryPeer(t *testing.T) {
	server := newTestServer("localhost:4433")
	server.Config = &Config{
		Peers: []Peer{{Address: "peer1:4433"}, {Address: "hub1:4433"}, {Address: "hub2:4433"}},
	}

	server.init()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		server.ConnectPeers(ctx)
		close(done)
	}()

	// Each dial is marked connected synchronously in dialPeer before its
	// maintainPeer goroutine ever touches the network, so this should observe
	// all three addresses (unresolvable hosts are dialed as given) well before
	// any real dial to these unreachable hosts could complete.
	assert.Eventually(t, func() bool {
		return server.isConnected("peer1:4433") &&
			server.isConnected("hub1:4433") &&
			server.isConnected("hub2:4433")
	}, 5*time.Second, 20*time.Millisecond, "every PEERS address should be dialed")

	cancel()
	<-done
}

// TestResolvePeerAddrs verifies that resolvePeerAddrs passes IPs and
// unparseable entries through, and resolves a host to every address it has
// (localhost resolves to 127.0.0.1 and/or ::1).
func TestResolvePeerAddrs(t *testing.T) {
	ctx := context.Background()

	assert.Equal(t, []string{"127.0.0.1:4433"}, resolvePeerAddrs(ctx, "127.0.0.1:4433"))
	assert.Equal(t, []string{"no-port"}, resolvePeerAddrs(ctx, "no-port"))

	resolved := resolvePeerAddrs(ctx, "localhost:4433")
	require.NotEmpty(t, resolved)
	for _, r := range resolved {
		host, port, err := net.SplitHostPort(r)
		require.NoError(t, err)
		assert.Equal(t, "4433", port)
		assert.NotNil(t, net.ParseIP(host))
	}
}

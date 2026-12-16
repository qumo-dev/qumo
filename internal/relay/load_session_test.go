package relay

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/qumo-dev/gomoqt/moqt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The tests here drive the ceiling through real sessions, end to end.

// A relay at a resource's ceiling refuses the next handshake, and admits
// again once the resource has room; the sessions it holds stay.
func TestServer_HandleWebTransport_WebSocketFull(t *testing.T) {
	fake := &fakeAuth{}
	srv := newWebSocketTestServer(t, fake)
	m, load := swapLoad(t, srv)

	first := dialTest(t, srv, "")
	require.Eventually(t, func() bool { return m.clients() == 1 }, 5*time.Second, 10*time.Millisecond)
	useMemory(t, m, load, 95) // a resource at its ceiling

	_, err := dialWebSocket(t, srv, "/acme")

	require.Error(t, err, "the handshake is refused: no session opens")
	assert.Len(t, fake.received(), 1, "the refused session was not checked")
	assert.Equal(t, 1, m.clients(), "the session it holds stays")

	useMemory(t, m, load, 50)
	dialTest(t, srv, "")
	assert.Len(t, fake.received(), 2, "with room again it admits")
	assert.Eventually(t, func() bool { return m.clients() == 2 }, 5*time.Second, 10*time.Millisecond)
	require.NoError(t, first.CloseWithError(moqt.NoError, "done"))
}

// run judges on every tick until its context ends.
func TestLoadMonitor_Run(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, line := testMonitor(t, 1000, 0, 0)
		line.step = 1200 * 1000 / 8 * uint64(loadTick/time.Second) // 1,200 kbit/s
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			m.run(ctx)
		}()

		time.Sleep(loadWindow + 2*loadTick)
		synctest.Wait()

		assert.Equal(t, 1200.0, testutil.ToFloat64(m.egressGauge))
		assert.True(t, m.full.Load())
		assert.False(t, admits(m), "past the egress ceiling it refuses")

		cancel()
		synctest.Wait()
		select {
		case <-done:
		default:
			assert.Fail(t, "run did not return when its context ended")
		}
	})
}

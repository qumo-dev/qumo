package rtmp

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestListen(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		l, err := Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		defer l.Close()
		require.NotNil(t, l.Addr())

		type accepted struct {
			conn *Conn
			err  error
		}
		acceptCh := make(chan accepted, 1)
		go func() {
			conn, err := l.Accept()
			acceptCh <- accepted{conn: conn, err: err}
		}()

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		clientConn, err := Dial(ctx, l.Addr().String())
		require.NoError(t, err)
		defer clientConn.Close()

		select {
		case got := <-acceptCh:
			require.NoError(t, got.err)
			// A nil connection with a nil error would otherwise only show
			// up as a panic when it is closed.
			require.NotNil(t, got.conn)
			defer got.conn.Close()
		case <-time.After(2 * time.Second):
			require.FailNow(t, "timeout waiting for Accept")
		}
	})

	t.Run("error", func(t *testing.T) {
		// A port that cannot exist, on an address that needs no lookup: the
		// failure is the port's, whatever the resolver would do with a name.
		_, err := Listen("tcp", "127.0.0.1:-1")

		assert.Error(t, err)
	})
}

func TestListener_Close(t *testing.T) {
	l, err := Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	errCh := make(chan error, 1)
	go func() {
		_, err := l.Accept()
		errCh <- err
	}()

	// Whether Accept is already blocked or not yet called, it must return an
	// error once the listener is closed.
	require.NoError(t, l.Close())

	select {
	case err := <-errCh:
		assert.Error(t, err, "Accept after Close")
	case <-time.After(time.Second):
		require.FailNow(t, "timeout waiting for Accept to return after Close")
	}
}

// TestListener_Accept_RepeatedStallsDoNotBlock verifies that a failed
// handshake does not tear down the listener: Accept skips a burst of clients
// that send garbage and close (immediate failure) plus one that connects and
// stays silent (handshake read deadline), then serves a well-behaved client.
// A bad client (probe, port scan, half-open conn) must not kill ingest, and a
// loop that only recovered once (e.g. drained a one-slot error path) fails
// here too.
func TestListener_Accept_RepeatedStallsDoNotBlock(t *testing.T) {
	// Shorten the handshake timeout so the test does not wait 10s.
	old := handshakeTimeout
	handshakeTimeout = 100 * time.Millisecond
	t.Cleanup(func() { handshakeTimeout = old })

	l, err := Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer l.Close()

	connCh := make(chan *Conn, 1)
	errCh := make(chan error, 1)
	go func() {
		c, aerr := l.Accept()
		if aerr != nil {
			errCh <- aerr
			return
		}
		connCh <- c
	}()

	// A burst of clients that each connect, send malformed handshake bytes,
	// and close — every one must fail the handshake and be skipped.
	const badBurst = 5
	for i := range badBurst {
		c, derr := net.Dial("tcp", l.Addr().String())
		require.NoError(t, derr, "dial bad client %d", i)
		_, _ = c.Write([]byte("not an rtmp handshake"))
		_ = c.Close()
	}
	// Plus a staller that connects and sends nothing — exercising both the
	// immediate-failure and the timeout-failure paths back-to-back.
	stalled, serr := net.Dial("tcp", l.Addr().String())
	require.NoError(t, serr, "dial stalled client")
	defer stalled.Close()

	// Give the loop time to process the burst + the stall timeout.
	time.Sleep(handshakeTimeout + 250*time.Millisecond)

	// A well-behaved client must still be served, proving none of the bad
	// clients fatally wedged the listener.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	real, derr := Dial(ctx, l.Addr().String())
	require.NoError(t, derr, "Dial real client")
	defer real.Close()

	select {
	case c := <-connCh:
		_ = c.Close()
	case err := <-errCh:
		require.FailNow(t, "Accept returned error after bad-client burst", "%v", err)
	case <-time.After(2 * time.Second):
		require.FailNow(t, "Accept never recovered: a bad client in the burst fatally blocked the listener")
	}
}

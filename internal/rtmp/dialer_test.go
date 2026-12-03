package rtmp

import (
	"context"
	"io"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDial(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		defer ln.Close()

		errCh := make(chan error, 1)
		go func() {
			conn, err := ln.Accept()
			if err != nil {
				errCh <- err
				return
			}
			defer conn.Close()
			errCh <- serverHandshake(conn)
		}()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		conn, err := Dial(ctx, ln.Addr().String())
		require.NoError(t, err)
		defer conn.Close()

		assert.NoError(t, <-errCh, "server handshake")
	})

	t.Run("dial error", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		// Dial a port that's very unlikely to be open
		_, err := Dial(ctx, "127.0.0.1:1")
		assert.Error(t, err)
	})

	t.Run("handshake error", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		defer ln.Close()

		go func() {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			// Immediately close connection to cause handshake error
			conn.Close()
		}()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		_, err = Dial(ctx, ln.Addr().String())
		assert.Error(t, err)
	})
}

// The success path of ClientConn is covered by TestHandshakeIntegration.
func TestClientConn_HandshakeError(t *testing.T) {
	// One-entry queues: the error repeats on every call.
	conn := &fakeNetConn{
		Reads:  []connResult{{Err: io.ErrUnexpectedEOF}},
		Writes: []connResult{{Err: io.ErrUnexpectedEOF}},
	}

	_, err := ClientConn(conn)
	assert.ErrorIs(t, err, io.ErrUnexpectedEOF)
}

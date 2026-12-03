package rtsp

import (
	"net"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestListen(t *testing.T) {
	tests := []struct {
		name    string
		network string
		address string
		wantErr bool
	}{
		{
			name:    "valid tcp",
			network: "tcp",
			address: "127.0.0.1:0",
			wantErr: false,
		},
		{
			name:    "invalid network",
			network: "invalid",
			address: "127.0.0.1:0",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			l, err := Listen(tt.network, tt.address)
			if tt.wantErr {
				require.Error(t, err)
				require.Nil(t, l)
			} else {
				require.NoError(t, err)
				require.NotNil(t, l)
				err = l.Close()
				require.NoError(t, err)
			}
		})
	}
}

func TestListener_Accept(t *testing.T) {
	l, err := Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer l.Close()

	done := make(chan struct{})

	go func() {
		defer close(done)
		conn, dialErr := net.Dial("tcp", l.Addr().String())
		assert.NoError(t, dialErr)
		defer conn.Close()
	}()

	conn, err := l.Accept()
	require.NoError(t, err)
	require.NotNil(t, conn)
	defer conn.Close()

	<-done
}

func TestListener_Accept_Closed(t *testing.T) {
	l, err := Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	err = l.Close()
	require.NoError(t, err)

	conn, err := l.Accept()
	require.Error(t, err)
	require.Nil(t, conn)
	require.ErrorIs(t, err, net.ErrClosed)
}

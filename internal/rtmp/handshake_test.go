package rtmp

import (
	"bytes"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestChunk0EncodeDecode(t *testing.T) {
	original := handshakeChunk0{version: uint8(defaultClientVersion)}

	var buf bytes.Buffer
	require.NoError(t, original.encode(&buf))

	var decoded handshakeChunk0
	require.NoError(t, decoded.decode(&buf))
	assert.Equal(t, original.version, decoded.version)
}

func TestChunkC1EncodeDecode(t *testing.T) {
	var rnd [1528]byte
	for i := range rnd {
		rnd[i] = byte(i % 251)
	}

	original := handshakeChunk1{
		time: 0x01020304,
		rand: rnd,
	}

	var buf bytes.Buffer
	require.NoError(t, original.encode(&buf))
	assert.Equal(t, 1536, buf.Len())

	var decoded handshakeChunk1
	require.NoError(t, decoded.decode(&buf))
	assert.Equal(t, original.time, decoded.time)
	assert.Equal(t, original.rand, decoded.rand)
}

func TestChunk2EncodeDecode(t *testing.T) {
	var echo [1528]byte
	for i := range echo {
		echo[i] = byte((i * 3) % 251)
	}

	original := handshakeChunk2{
		receivedTimestamp: 0x11223344,
		readTime:          0x55667788,
		echo:              echo,
	}

	var buf bytes.Buffer
	require.NoError(t, original.encode(&buf))
	assert.Equal(t, 1536, buf.Len())

	var decoded handshakeChunk2
	require.NoError(t, decoded.decode(&buf))
	assert.Equal(t, original.receivedTimestamp, decoded.receivedTimestamp)
	assert.Equal(t, original.readTime, decoded.readTime)
	assert.Equal(t, original.echo, decoded.echo)
}

func TestChunkDecodeShortRead(t *testing.T) {
	tests := map[string]struct {
		decode  func(r io.Reader) error
		input   []byte
		wantErr error
	}{
		"chunk0 empty": {
			decode:  func(r io.Reader) error { var c handshakeChunk0; return c.decode(r) },
			input:   nil,
			wantErr: io.EOF,
		},
		"chunkC1 truncated": {
			decode:  func(r io.Reader) error { var c handshakeChunk1; return c.decode(r) },
			input:   make([]byte, 100),
			wantErr: io.ErrUnexpectedEOF,
		},
		"chunk2 truncated": {
			decode:  func(r io.Reader) error { var c handshakeChunk2; return c.decode(r) },
			input:   make([]byte, 100),
			wantErr: io.ErrUnexpectedEOF,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			assert.ErrorIs(t, tt.decode(bytes.NewReader(tt.input)), tt.wantErr)
		})
	}
}

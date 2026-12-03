package rtmp

import (
	"bytes"
	"errors"
	"io"
	"net"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestMessageRoundTrip exercises the full path: write chunks → read message.
func TestMessageRoundTrip(t *testing.T) {
	payload := bytes.Repeat([]byte{0xAB}, 300) // larger than default chunk size (128)

	server, client := net.Pipe()
	defer server.Close()
	defer client.Close()

	writerConn := newConn(client)
	readerConn := newConn(server)

	errCh := make(chan error, 1)
	go func() {
		errCh <- writerConn.writeRawMessage(csidVideo, &rawMessage{
			typeID:    messageTypeVideo,
			streamID:  1,
			timestamp: 1000,
			payload:   payload,
		})
	}()

	msg, err := readerConn.readMessage()
	require.NoError(t, err)
	require.NoError(t, <-errCh)

	assert.Equal(t, messageTypeVideo, msg.typeID)
	assert.Equal(t, messageStreamID(1), msg.streamID)
	assert.Equal(t, uint32(1000), msg.timestamp)
	assert.Equal(t, payload, msg.payload)
}

// TestExtendedTimestampRoundTrip verifies that timestamps >= 0xFFFFFF are
// encoded and decoded correctly using the extended timestamp field.
func TestExtendedTimestampRoundTrip(t *testing.T) {
	payload := []byte{0x01, 0x02, 0x03}

	server, client := net.Pipe()
	defer server.Close()
	defer client.Close()

	writerConn := newConn(client)
	readerConn := newConn(server)

	ts := uint32(0x01000000) // > 0xFFFFFF

	errCh := make(chan error, 1)
	go func() {
		errCh <- writerConn.writeRawMessage(csidAudio, &rawMessage{
			typeID:    messageTypeAudio,
			streamID:  1,
			timestamp: ts,
			payload:   payload,
		})
	}()

	msg, err := readerConn.readMessage()
	require.NoError(t, err)
	require.NoError(t, <-errCh)

	assert.Equal(t, ts, msg.timestamp)
}

// TestSetChunkSizeHandling verifies that a SetChunkSize control message
// updates the reader's chunk size so that subsequent large messages decode.
func TestSetChunkSizeHandling(t *testing.T) {
	server, client := net.Pipe()
	defer server.Close()
	defer client.Close()

	writerConn := newConn(client)
	readerConn := newConn(server)

	errCh := make(chan error, 1)

	go func() {
		// Send SetChunkSize(512).
		var buf bytes.Buffer
		(&messageSetChunkSize{ChunkSize: 512}).encode(&buf)
		if err := writerConn.writeRawMessage(csidControl, &rawMessage{
			typeID:  messageTypeSetChunkSize,
			payload: buf.Bytes(),
		}); err != nil {
			errCh <- err
			return
		}
		writerConn.writeChunkSize = 512

		// Send payload larger than old chunk size (128) but fits in new (512).
		payload := bytes.Repeat([]byte{0xCD}, 400)
		errCh <- writerConn.writeRawMessage(csidVideo, &rawMessage{
			typeID:    messageTypeVideo,
			streamID:  1,
			timestamp: 100,
			payload:   payload,
		})
	}()

	msg, err := readerConn.readMessage()
	require.NoError(t, err, "readMessage (SetChunkSize)")
	require.NoError(t, readerConn.handleControlMessage(msg))

	// Decoding this 400-byte message in 512-byte chunks only works if the
	// reader adopted the new chunk size.
	msg, err = readerConn.readMessage()
	require.NoError(t, err, "readMessage (video)")
	require.NoError(t, <-errCh)
	assert.Len(t, msg.payload, 400)
}

// TestServerClientNegotiation exercises AcceptStream / OpenStream end-to-end.
func TestServerClientNegotiation(t *testing.T) {
	serverTransport, clientTransport := net.Pipe()
	defer serverTransport.Close()
	defer clientTransport.Close()

	serverConn := newConn(serverTransport)
	clientConn := newConn(clientTransport)

	type readerResult struct {
		reader *MessageReader
		err    error
	}
	type writerResult struct {
		writer *MessageWriter
		err    error
	}

	acceptCh := make(chan readerResult, 1)
	openCh := make(chan writerResult, 1)

	go func() {
		r, err := serverConn.AcceptStream()
		acceptCh <- readerResult{r, err}
	}()
	go func() {
		w, err := clientConn.OpenStream("live", "test-key")
		openCh <- writerResult{w, err}
	}()

	ar := <-acceptCh
	require.NoError(t, ar.err, "AcceptStream")
	or := <-openCh
	require.NoError(t, or.err, "OpenStream")

	assert.Equal(t, "live", ar.reader.App())
	assert.Equal(t, "test-key", ar.reader.StreamKey())
	assert.Equal(t, "live", or.writer.App())
	assert.Equal(t, "test-key", or.writer.StreamKey())

	// Send a video frame from client and read it on server.
	frame := &Frame{
		Type:      FrameTypeVideo,
		Timestamp: 100,
		Data:      []byte{0x17, 0x01, 0x00, 0x00, 0x00},
	}

	errCh := make(chan error, 1)
	go func() {
		errCh <- or.writer.WriteFrame(frame)
	}()

	got, err := ar.reader.ReadFrame()
	require.NoError(t, err)
	require.NoError(t, <-errCh)
	assert.Equal(t, FrameTypeVideo, got.Type)
	assert.Equal(t, uint32(100), got.Timestamp)
	assert.Equal(t, frame.Data, got.Data)
}

// TestHandshakeIntegration tests the full handshake over net.Pipe.
func TestHandshakeIntegration(t *testing.T) {
	serverTransport, clientTransport := net.Pipe()
	defer serverTransport.Close()
	defer clientTransport.Close()

	errCh := make(chan error, 2)
	var serverC, clientC *Conn

	go func() {
		c, err := ServerConn(serverTransport)
		serverC = c
		errCh <- err
	}()
	go func() {
		c, err := ClientConn(clientTransport)
		clientC = c
		errCh <- err
	}()

	for range 2 {
		require.NoError(t, <-errCh, "handshake")
	}

	require.NotNil(t, serverC)
	require.NotNil(t, clientC)

	_ = serverC.Close()
	_ = clientC.Close()
}

// TestZeroLengthMessage verifies that a zero-byte payload message round-trips.
func TestZeroLengthMessage(t *testing.T) {
	server, client := net.Pipe()
	defer server.Close()
	defer client.Close()

	writerConn := newConn(client)
	readerConn := newConn(server)

	errCh := make(chan error, 1)
	go func() {
		errCh <- writerConn.writeRawMessage(csidControl, &rawMessage{
			typeID:  messageTypeUserControl,
			payload: nil,
		})
	}()

	msg, err := readerConn.readMessage()
	require.NoError(t, err)
	require.NoError(t, <-errCh)
	assert.Equal(t, messageTypeUserControl, msg.typeID)
	assert.Empty(t, msg.payload)
}

// TestMultipleMessagesOnSameChunkStream tests reading several messages
// on the same chunk stream (exercises fmt 3 continuation for new messages).
func TestMultipleMessagesOnSameChunkStream(t *testing.T) {
	server, client := net.Pipe()
	defer server.Close()
	defer client.Close()

	writerConn := newConn(client)
	readerConn := newConn(server)

	payloads := [][]byte{
		bytes.Repeat([]byte{0x01}, 50),
		bytes.Repeat([]byte{0x02}, 50),
		bytes.Repeat([]byte{0x03}, 50),
	}

	errCh := make(chan error, 1)
	go func() {
		for i, p := range payloads {
			if err := writerConn.writeRawMessage(csidAudio, &rawMessage{
				typeID:    messageTypeAudio,
				streamID:  1,
				timestamp: uint32(i * 100),
				payload:   p,
			}); err != nil {
				errCh <- err
				return
			}
		}
		errCh <- nil
	}()

	for i, want := range payloads {
		msg, err := readerConn.readMessage()
		require.NoError(t, err, "readMessage[%d]", i)
		assert.Equal(t, want, msg.payload, "payload[%d]", i)
	}

	require.NoError(t, <-errCh)
}

// BenchmarkMessageRoundTrip measures the throughput of writing and reading
// a realistic-sized video frame over the chunk layer.
func BenchmarkMessageRoundTrip(b *testing.B) {
	server, client := net.Pipe()
	defer server.Close()
	defer client.Close()

	writerConn := newConn(client)
	writerConn.writeChunkSize = 4096
	readerConn := newConn(server)
	readerConn.readChunkSize = 4096

	payload := make([]byte, 4000)
	for i := range payload {
		payload[i] = byte(i)
	}

	errCh := make(chan error, 1)
	go func() {
		for range b.N {
			if err := writerConn.writeRawMessage(csidVideo, &rawMessage{
				typeID:    messageTypeVideo,
				streamID:  1,
				timestamp: 33,
				payload:   payload,
			}); err != nil {
				errCh <- err
				return
			}
		}
		errCh <- nil
	}()

	b.SetBytes(int64(len(payload)))
	b.ResetTimer()

	for range b.N {
		if _, err := readerConn.readMessage(); err != nil {
			b.Fatal(err)
		}
	}

	if err := <-errCh; err != nil {
		b.Fatal(err)
	}
}

// TestMessageReader_Close verifies sending stream EOF and closing connection.
func TestMessageReader_Close(t *testing.T) {
	server, client := net.Pipe()
	defer server.Close()
	defer client.Close()

	readerConn := newConn(client)
	reader := &MessageReader{conn: readerConn, streamID: 1, app: "live", streamKey: "key"}

	errCh := make(chan error, 1)
	go func() {
		errCh <- reader.Close()
	}()

	// The reader will send a user control message StreamEOF.
	serverConn := newConn(server)
	msg, err := serverConn.readMessage()
	require.NoError(t, err)
	assert.Equal(t, messageTypeUserControl, msg.typeID)

	var uc messageUserControl
	require.NoError(t, uc.decode(bytes.NewReader(msg.payload)))
	assert.Equal(t, userControlStreamEOF, uc.EventType)

	// Since we close the underlying connection, reading again should give an error.
	_, err = serverConn.readMessage()
	assert.Error(t, err, "reading after close")

	assert.NoError(t, <-errCh, "Close")
}

// TestMessageWriter_Close verifies sending deleteStream and closing connection.
func TestMessageWriter_Close(t *testing.T) {
	server, client := net.Pipe()
	defer server.Close()
	defer client.Close()

	writerConn := newConn(client)
	writer := &MessageWriter{conn: writerConn, streamID: 1, app: "live", streamKey: "key"}

	errCh := make(chan error, 1)
	go func() {
		errCh <- writer.Close()
	}()

	// The writer will send an AMF0 command deleteStream.
	serverConn := newConn(server)
	msg, err := serverConn.readMessage()
	require.NoError(t, err)
	assert.Equal(t, messageTypeAMF0Command, msg.typeID)

	name, _, _, err := serverConn.readCommand(msg)
	require.NoError(t, err)
	assert.Equal(t, commandMessageNameDeleteStream, name)

	// Since we close the underlying connection, reading again should give an error.
	_, err = serverConn.readMessage()
	assert.Error(t, err, "reading after close")

	assert.NoError(t, <-errCh, "Close")
}

func TestConn_AcceptStream_Errors(t *testing.T) {
	server, client := net.Pipe()
	defer server.Close()
	defer client.Close()

	conn := newConn(server)
	client.Close() // Cause readMessage to fail
	_, err := conn.AcceptStream()
	assert.Error(t, err)
}

func TestConn_OpenStream_Errors(t *testing.T) {
	server, client := net.Pipe()
	defer server.Close()
	defer client.Close()

	conn := newConn(server)
	client.Close() // Cause read/write to fail
	_, err := conn.OpenStream("live", "test")
	assert.Error(t, err)
}

func TestConn_LocalRemoteAddr(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer l.Close()

	client, err := net.Dial("tcp", l.Addr().String())
	require.NoError(t, err)
	defer client.Close()

	conn := newConn(client)
	assert.Equal(t, client.LocalAddr(), conn.LocalAddr())
	assert.Equal(t, client.RemoteAddr(), conn.RemoteAddr())
}

func TestConn_AcceptStreamFunc(t *testing.T) {
	refused := errors.New("no credential")
	tests := map[string]struct {
		allowErr error
		wantErr  error
	}{
		"allowed": {},
		"refused": {allowErr: refused, wantErr: ErrPublishDenied},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			serverTransport, clientTransport := net.Pipe()
			defer serverTransport.Close()
			defer clientTransport.Close()
			serverConn := newConn(serverTransport)
			clientConn := newConn(clientTransport)
			var gotApp, gotKey string
			accepted := make(chan error, 1)
			go func() {
				_, err := serverConn.AcceptStreamFunc(func(app, streamKey string) error {
					gotApp, gotKey = app, streamKey
					return tt.allowErr
				})
				accepted <- err
			}()

			_, err := clientConn.OpenStream("live", "cam?jwt=t")
			require.NoError(t, err)
			// The client reads no status after publishing; drain what the
			// server answers so its write on the pipe completes.
			go func() { _, _ = io.Copy(io.Discard, clientTransport) }()
			err = <-accepted

			if tt.wantErr != nil {
				assert.ErrorIs(t, err, tt.wantErr)
				assert.ErrorIs(t, err, tt.allowErr, "the check's reason is kept")
			} else {
				assert.NoError(t, err)
			}
			assert.Equal(t, "live", gotApp)
			assert.Equal(t, "cam?jwt=t", gotKey, "the stream key as published, query and all")
		})
	}
}

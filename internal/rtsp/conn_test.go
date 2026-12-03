package rtsp

import (
	"bytes"
	"io"
	"net"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// low-level utility: net.Conn is the seam newConn takes.
var _ net.Conn = (*fakeConn)(nil)

// fakeConn is a net.Conn that reads from readBuf and records writes in
// writeBuf. The zero value is usable: an empty readBuf reads io.EOF.
type fakeConn struct {
	readBuf  bytes.Buffer
	writeBuf bytes.Buffer
	closed   bool
}

func (f *fakeConn) Read(b []byte) (int, error) {
	if f.closed {
		return 0, io.EOF
	}
	return f.readBuf.Read(b)
}

func (f *fakeConn) Write(b []byte) (int, error) {
	if f.closed {
		return 0, io.ErrClosedPipe
	}
	return f.writeBuf.Write(b)
}

func (f *fakeConn) Close() error {
	f.closed = true
	return nil
}

func (f *fakeConn) LocalAddr() net.Addr {
	return &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 1234}
}

func (f *fakeConn) RemoteAddr() net.Addr {
	return &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 5678}
}

func (f *fakeConn) SetDeadline(time.Time) error      { return nil }
func (f *fakeConn) SetReadDeadline(time.Time) error  { return nil }
func (f *fakeConn) SetWriteDeadline(time.Time) error { return nil }

func TestConn_ReadRequest(t *testing.T) {
	tests := map[string]struct {
		input     string
		wantReq   *Request
		wantFrame *InterleavedFrame
		wantErr   bool
	}{
		"standard request": {
			input: "OPTIONS rtsp://example.com/media.mp4 RTSP/1.0\r\nCSeq: 1\r\n\r\n",
			wantReq: &Request{
				Method: MethodOptions,
				URL:    &url.URL{Scheme: "rtsp", Host: "example.com", Path: "/media.mp4"},
				Proto:  "RTSP/1.0",
				Header: http.Header{"Cseq": []string{"1"}},
			},
		},
		"interleaved frame": {
			input:     string([]byte{'$', 0, 0, 4, 'a', 'b', 'c', 'd'}),
			wantFrame: &InterleavedFrame{Channel: 0, Payload: []byte{'a', 'b', 'c', 'd'}},
		},
		"malformed interleaved frame": {
			input:   string([]byte{'$', 0, 0, 4, 'a'}), // Incomplete payload
			wantErr: true,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			fc := &fakeConn{}
			fc.readBuf.WriteString(tt.input)
			conn := newConn(fc)

			req, frame, err := conn.ReadRequest()

			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantFrame, frame)
			if tt.wantReq == nil {
				assert.Nil(t, req)
				return
			}
			require.NotNil(t, req)
			assert.Equal(t, tt.wantReq.Method, req.Method)
			assert.Equal(t, tt.wantReq.URL.String(), req.URL.String())
			assert.Equal(t, tt.wantReq.Proto, req.Proto)
			assert.Equal(t, tt.wantReq.Header, req.Header)
		})
	}
}

func TestConn_ReadResponse(t *testing.T) {
	req := &Request{
		Method: MethodOptions,
		URL:    &url.URL{Scheme: "rtsp", Host: "example.com", Path: "/media.mp4"},
		Proto:  "RTSP/1.0",
		Header: http.Header{"Cseq": []string{"1"}},
	}

	tests := map[string]struct {
		input     string
		wantResp  *Response
		wantFrame *InterleavedFrame
	}{
		"standard response": {
			input: "RTSP/1.0 200 OK\r\nCSeq: 1\r\n\r\n",
			wantResp: &Response{
				Proto:      "RTSP/1.0",
				StatusCode: 200,
				Status:     "200 OK",
				Header:     http.Header{"Cseq": []string{"1"}},
			},
		},
		"interleaved frame": {
			input:     string([]byte{'$', 1, 0, 2, 'o', 'k'}),
			wantFrame: &InterleavedFrame{Channel: 1, Payload: []byte{'o', 'k'}},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			fc := &fakeConn{}
			fc.readBuf.WriteString(tt.input)
			conn := newConn(fc)

			resp, frame, err := conn.ReadResponse(req)

			require.NoError(t, err)
			assert.Equal(t, tt.wantFrame, frame)
			if tt.wantResp == nil {
				assert.Nil(t, resp)
				return
			}
			require.NotNil(t, resp)
			assert.Equal(t, tt.wantResp.Proto, resp.Proto)
			assert.Equal(t, tt.wantResp.StatusCode, resp.StatusCode)
			assert.Equal(t, tt.wantResp.Status, resp.Status)
			assert.Equal(t, tt.wantResp.Header, resp.Header)
		})
	}
}

func TestConn_WriteRequest(t *testing.T) {
	fc := &fakeConn{}
	conn := newConn(fc)

	req := &Request{
		Method: MethodPlay,
		URL:    &url.URL{Scheme: "rtsp", Host: "example.com", Path: "/stream"},
		Proto:  "RTSP/1.0",
		Header: http.Header{
			"CSeq":    []string{"2"},
			"Session": []string{"12345678"},
		},
	}

	require.NoError(t, conn.WriteRequest(req))
	assert.Truef(t, bytes.HasPrefix(fc.writeBuf.Bytes(), []byte("PLAY rtsp://example.com/stream RTSP/1.0\r\n")),
		"output does not start with the request line: %q", fc.writeBuf.String())
}

func TestConn_WriteResponse(t *testing.T) {
	fc := &fakeConn{}
	conn := newConn(fc)

	resp := &Response{
		Proto:      "RTSP/1.0",
		StatusCode: 200,
		Status:     "200 OK",
		Header:     http.Header{"CSeq": []string{"3"}},
	}

	require.NoError(t, conn.WriteResponse(resp))
	assert.Truef(t, bytes.HasPrefix(fc.writeBuf.Bytes(), []byte("RTSP/1.0 200 OK\r\n")),
		"output does not start with the status line: %q", fc.writeBuf.String())
}

func TestConn_WriteInterleavedFrame(t *testing.T) {
	fc := &fakeConn{}
	conn := newConn(fc)

	frame := &InterleavedFrame{
		Channel: 2,
		Payload: []byte{0x00, 0x01, 0x02, 0x03},
	}

	require.NoError(t, conn.WriteInterleavedFrame(frame))
	assert.Equal(t, []byte{'$', 2, 0, 4, 0x00, 0x01, 0x02, 0x03}, fc.writeBuf.Bytes())
}

func TestConn_RemoteAddr(t *testing.T) {
	conn := newConn(&fakeConn{})

	addr := conn.RemoteAddr()
	require.NotNil(t, addr)
	assert.Equal(t, "127.0.0.1:5678", addr.String())
}

func TestConn_Close(t *testing.T) {
	fc := &fakeConn{}
	conn := newConn(fc)

	require.NoError(t, conn.Close())
	assert.True(t, fc.closed)
}

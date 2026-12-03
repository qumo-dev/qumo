package rtsp

import (
	"bufio"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReadRequest(t *testing.T) {
	tests := map[string]struct {
		input   string
		wantErr bool
		check   func(*testing.T, *Request)
	}{
		"valid without body": {
			input: "OPTIONS rtsp://example.com/media.mp4 RTSP/1.0\r\nCSeq: 1\r\n\r\n",
			check: func(t *testing.T, req *Request) {
				assert.Equal(t, MethodOptions, req.Method)
				assert.Equal(t, "rtsp://example.com/media.mp4", req.URL.String())
				assert.Equal(t, "RTSP/1.0", req.Proto)
				assert.Equal(t, "1", req.Header.Get("CSeq"))
				assert.Nil(t, req.Body)
			},
		},
		"valid with body": {
			input: "ANNOUNCE rtsp://example.com/media.mp4 RTSP/1.0\r\nCSeq: 1\r\nContent-Length: 4\r\n\r\ntest",
			check: func(t *testing.T, req *Request) {
				assert.Equal(t, MethodAnnounce, req.Method)
				require.NotNil(t, req.Body)
				b, err := io.ReadAll(req.Body)
				require.NoError(t, err)
				assert.Equal(t, "test", string(b))
			},
		},
		"malformed request line": {
			input:   "OPTIONS rtsp://example.com/media.mp4\r\n\r\n",
			wantErr: true,
		},
		"invalid URL": {
			input:   "OPTIONS ://example.com/media.mp4 RTSP/1.0\r\n\r\n",
			wantErr: true,
		},
		"malformed headers": {
			input:   "OPTIONS rtsp://example.com/media.mp4 RTSP/1.0\r\nCSeq 1\r\n\r\n",
			wantErr: true,
		},
		"invalid Content-Length": {
			input:   "ANNOUNCE rtsp://example.com/media.mp4 RTSP/1.0\r\nContent-Length: invalid\r\n\r\n",
			wantErr: true,
		},
		"EOF": {
			input:   "OPTIONS rtsp://example.com/media.mp4 RTSP/1.0\r\nCSeq: 1",
			wantErr: true,
		},
		"EOF before headers": {
			input:   "",
			wantErr: true,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			req, err := ReadRequest(bufio.NewReader(strings.NewReader(tt.input)))
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			tt.check(t, req)
		})
	}
}

func TestReadResponse(t *testing.T) {
	tests := map[string]struct {
		input   string
		wantErr bool
		check   func(*testing.T, *Response)
	}{
		"valid without body": {
			input: "RTSP/1.0 200 OK\r\nCSeq: 1\r\n\r\n",
			check: func(t *testing.T, resp *Response) {
				assert.Equal(t, "RTSP/1.0", resp.Proto)
				assert.Equal(t, 200, resp.StatusCode)
				assert.Equal(t, "200 OK", resp.Status)
				assert.Equal(t, "1", resp.Header.Get("CSeq"))
				assert.Nil(t, resp.Body)
			},
		},
		"valid with body": {
			input: "RTSP/1.0 200 OK\r\nCSeq: 1\r\nContent-Length: 4\r\n\r\ntest",
			check: func(t *testing.T, resp *Response) {
				assert.Equal(t, 200, resp.StatusCode)
				require.NotNil(t, resp.Body)
				b, err := io.ReadAll(resp.Body)
				require.NoError(t, err)
				assert.Equal(t, "test", string(b))
			},
		},
		"malformed response line": {
			input:   "RTSP/1.0\r\n\r\n",
			wantErr: true,
		},
		"invalid status code": {
			input:   "RTSP/1.0 OK OK\r\n\r\n",
			wantErr: true,
		},
		"malformed headers": {
			input:   "RTSP/1.0 200 OK\r\nCSeq 1\r\n\r\n",
			wantErr: true,
		},
		"invalid Content-Length": {
			input:   "RTSP/1.0 200 OK\r\nContent-Length: invalid\r\n\r\n",
			wantErr: true,
		},
		"EOF": {
			input:   "RTSP/1.0 200 OK\r\nCSeq: 1",
			wantErr: true,
		},
		"EOF before headers": {
			input:   "",
			wantErr: true,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			resp, err := ReadResponse(bufio.NewReader(strings.NewReader(tt.input)), nil)
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			tt.check(t, resp)
		})
	}
}

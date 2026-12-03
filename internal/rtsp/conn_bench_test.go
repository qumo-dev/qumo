package rtsp

import (
	"io"
	"net"
	"net/url"
	"testing"
	"time"
)

// fakeSinkConn is a net.Conn for write benchmarks that discards written bytes
// so b.N iterations do not accumulate memory. It does NOT reuse fakeConn from
// conn_test.go: that fake records writes in a bytes.Buffer, which would grow
// without bound under benchmark load.
type fakeSinkConn struct{}

func (fakeSinkConn) Read([]byte) (int, error)         { return 0, io.EOF }
func (fakeSinkConn) Write(b []byte) (int, error)      { return len(b), nil }
func (fakeSinkConn) Close() error                     { return nil }
func (fakeSinkConn) LocalAddr() net.Addr              { return nil }
func (fakeSinkConn) RemoteAddr() net.Addr             { return nil }
func (fakeSinkConn) SetDeadline(time.Time) error      { return nil }
func (fakeSinkConn) SetReadDeadline(time.Time) error  { return nil }
func (fakeSinkConn) SetWriteDeadline(time.Time) error { return nil }

func BenchmarkConnWriteRequest(b *testing.B) {
	conn := newConn(fakeSinkConn{})

	u, err := url.Parse("rtsp://example.com/media.mp4")
	if err != nil {
		b.Fatalf("url.Parse: %v", err)
	}
	req := &Request{
		Method: MethodPlay,
		URL:    u,
		Proto:  "RTSP/1.0",
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := conn.WriteRequest(req); err != nil {
			b.Fatalf("WriteRequest: %v", err)
		}
	}
}

func BenchmarkConnWriteInterleavedFrame(b *testing.B) {
	conn := newConn(fakeSinkConn{})
	frame := &InterleavedFrame{Channel: 0, Payload: make([]byte, 1024)}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := conn.WriteInterleavedFrame(frame); err != nil {
			b.Fatalf("WriteInterleavedFrame: %v", err)
		}
	}
}

func BenchmarkConnWriteInterleavedFrame_Concurrent(b *testing.B) {
	conn := newConn(fakeSinkConn{})
	frame := &InterleavedFrame{Channel: 0, Payload: make([]byte, 1024)}

	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			_ = conn.WriteInterleavedFrame(frame)
		}
	})
}

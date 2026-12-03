package ingest

import (
	"net"
	"net/url"
	"strconv"
	"testing"

	"github.com/qumo-dev/qumo/internal/rtsp"
)

// BenchmarkRTSPConnCycle measures the per-connection accept→handle→teardown
// cost of the accept loop. Each iteration opens a fresh loopback connection,
// issues one OPTIONS request, reads the response, and closes.
func BenchmarkRTSPConnCycle(b *testing.B) {
	addr := startRTSPServer(b, nil)
	u, err := url.Parse("rtsp://" + addr.String() + "/bench")
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		c, err := net.Dial("tcp", addr.String())
		if err != nil {
			b.Fatal(err)
		}
		rc := rtsp.NewConn(c)
		req := &rtsp.Request{
			Method: rtsp.MethodOptions,
			URL:    u,
			Proto:  "RTSP/1.0",
			Header: map[string][]string{},
		}
		req.Header.Set("CSeq", strconv.Itoa(1))
		if err := rc.WriteRequest(req); err != nil {
			b.Fatal(err)
		}
		if _, _, err := rc.ReadResponse(req); err != nil {
			b.Fatal(err)
		}
		_ = c.Close()
	}
}

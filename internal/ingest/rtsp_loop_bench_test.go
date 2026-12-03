package ingest

import (
	"fmt"
	"net"
	"testing"

	"github.com/qumo-dev/qumo/internal/rtsp"
)

// BenchmarkRTSPAnnounceLoop drives handleConn's request loop with several
// ANNOUNCE requests on a single connection. Each ANNOUNCE establishes a fresh
// ingest Session, closing the previous one first.
func BenchmarkRTSPAnnounceLoop(b *testing.B) {
	addr := startRTSPServer(b, nil)
	const announcesPerConn = 5
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		c, err := net.Dial("tcp", addr.String())
		if err != nil {
			b.Fatal(err)
		}
		rc := rtsp.NewConn(c)
		for j := range announcesPerConn {
			// Paths differ so each re-announce on the connection gets a new Session.
			req := announceRequest(b, addr, fmt.Sprintf("/bench%d", j), j+1)
			if err := rc.WriteRequest(req); err != nil {
				b.Fatal(err)
			}
			if _, _, err := rc.ReadResponse(req); err != nil {
				b.Fatal(err)
			}
		}
		_ = c.Close()
	}
}

//go:build integration

package integration

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/qumo-dev/gomoqt/moqt"
	"github.com/qumo-dev/qumo/internal/ffpub"
	"github.com/qumo-dev/qumo/internal/ingest"
	"github.com/stretchr/testify/require"
)

// TestRTSPInterop_Matrix is the RTSP analogue of TestRTMPInterop_Matrix: it
// drives ffmpeg as an RTSP publisher (ANNOUNCE/RECORD, interleaved TCP) through
// interopMatrix, subscribes back over MoQT (WebTransport), and asserts the
// gate. It stands up an in-process RTSP ingest + MoQT subscriber endpoint
// sharing one TrackMux. Skips cleanly when ffmpeg is not on PATH.
//
// Run with: go test -tags=integration ./internal/integration/...
func TestRTSPInterop_Matrix(t *testing.T) {
	if !ffpub.Available() {
		t.Skip("ffmpeg not on PATH")
	}

	rtspAddr, serveURL := setupRTSPPipeline(t)
	runInteropMatrix(t, "rtsp://"+rtspAddr, serveURL)
}

// setupRTSPPipeline stands up an in-process RTSP ingest server and a MoQT
// subscriber endpoint (WebTransport) sharing one TrackMux. Returns the RTSP
// address (host:port) and the WebTransport subscriber URL (https://host:port/).
func setupRTSPPipeline(t *testing.T) (rtspAddr, serveURL string) {
	t.Helper()
	mux := moqt.NewTrackMux(0)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	// RTSP ingest server (plain TCP) on an ephemeral loopback port.
	rtspLn, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	rtspAddr = rtspLn.Addr().String()
	require.NoError(t, rtspLn.Close())
	rtspSrv := ingest.NewRTSPServer(ingest.RTSPConfig{Addr: rtspAddr, TrackMux: mux})
	go func() { _ = rtspSrv.ListenAndServe(ctx) }()

	// Gate ffmpeg on RTSP readiness. Unlike the RTMP listener, the RTSP
	// listener does no handshake in Accept and dispatches each connection to
	// its own goroutine, so a probe connect/close cannot tear it down.
	require.Eventually(t, func() bool {
		c, derr := net.DialTimeout("tcp", rtspAddr, 200*time.Millisecond)
		if derr == nil {
			_ = c.Close()
			return true
		}
		return false
	}, 5*time.Second, 50*time.Millisecond, "RTSP ingest never became reachable")

	return rtspAddr, serveMoQ(t, mux)
}

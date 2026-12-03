//go:build integration

// Package relay integration test. Tagged `integration` so it stays out of the
// default `go test ./...` unit run (it stands up real QUIC relays); run it with
// `go test -tags=integration ./internal/relay/...`.
package relay

import (
	"context"
	"crypto/tls"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/quic-go/quic-go"
	"github.com/qumo-dev/gomoqt/moqt"
	"github.com/stretchr/testify/require"
)

// TestPeerDiscovery_EdgeConnectsToHubViaPeers is an in-process
// integration test for the PEERS path: a real edge relay, configured with
// Peers pointing at a real hub relay, completes a QUIC/MOQT
// handshake to it. No Docker or Nomad required — this complements the manual
// docker/nomad simulation and would catch regressions in the dial loop (e.g.
// the #93 class, where an edge filtered out all hubs).
func TestPeerDiscovery_EdgeConnectsToHubViaPeers(t *testing.T) {
	cert, pool := chainCert(t)

	quicCfg := &quic.Config{
		EnableDatagrams: true,
		KeepAlivePeriod: 5 * time.Second,
		MaxIdleTimeout:  30 * time.Second,
	}
	serverTLS := &tls.Config{
		Certificates: []tls.Certificate{cert},
		NextProtos:   []string{moqt.NextProtoMOQ},
		MinVersion:   tls.VersionTLS13,
	}
	dialerTLS := chainDialerTLS(pool)

	// ── Hub relay: a real QUIC listener on an ephemeral loopback port ──
	hubAddr := chainFreeAddr(t)
	hub := &Server{
		MOQServer: &moqt.Server{Addr: hubAddr, TLSConfig: serverTLS, QUICConfig: quicCfg},
		MOQDialer: &moqt.Dialer{TLSConfig: dialerTLS, QUICConfig: quicCfg},
		Config:    &Config{NodeID: "hub-1", Role: "hub"},
		Authorize: admitUnchecked,
	}
	go func() { _ = hub.ListenAndServe() }()
	t.Cleanup(func() {
		// Shutdown (not Close) so teardown can't deadlock: while the edge still
		// holds the peer session open, Close() blocks forever; Shutdown honours
		// the timeout and force-closes, which lets the edge unwind.
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = hub.Shutdown(shutCtx)
	})

	// Wait until the hub is accepting QUIC/MOQT sessions before starting the edge,
	// so the edge's first dial succeeds rather than entering the 5s retry backoff.
	chainWaitReachable(t, hubAddr, pool, quicCfg)

	// ── Edge relay: PEERS pointed directly at the hub ──
	edge := &Server{
		MOQServer: &moqt.Server{Addr: "127.0.0.1:0", TLSConfig: serverTLS, QUICConfig: quicCfg},
		MOQDialer: &moqt.Dialer{TLSConfig: dialerTLS, QUICConfig: quicCfg},
		Config: &Config{
			NodeID: "edge-1", Role: "edge",
			Peers: []Peer{{Address: hubAddr}},
		},
		Authorize: admitUnchecked,
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go edge.ConnectPeers(ctx)

	// ── Assert: the edge dialed its peer and completed the handshake ──
	require.Eventually(t, func() bool {
		return testutil.ToFloat64(metricPeerDialAttempts.WithLabelValues(hubAddr, "ok")) >= 1
	}, 10*time.Second, 200*time.Millisecond, "edge never completed a QUIC handshake to the upstream hub")

	require.GreaterOrEqual(t, testutil.ToFloat64(metricPeersConnected), 1.0,
		"peers_connected should reflect the maintained edge→hub connection")
}

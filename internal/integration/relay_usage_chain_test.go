//go:build integration

package integration

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/qumo-dev/gomoqt/moqt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/qumo-dev/qumo/internal/auth"
	"github.com/qumo-dev/qumo/internal/meter"
	"github.com/qumo-dev/qumo/internal/relay"
	"github.com/qumo-dev/qumo/token"
	"github.com/qumo-dev/qumo/usage"
)

// usageRelay is a relay of a chain that reports usage to a sink of its own.
type usageRelay struct {
	addr  string
	srv   *relay.Server
	meter *meter.Reporter
	sink  *usageSink
}

// startUsageRelay starts a relay that verifies tokens with authorize and
// reports usage, peered as trust says; opts adjust it before it starts.
func startUsageRelay(t *testing.T, authorize func(context.Context, auth.Request) (*auth.Grant, error), trust *relay.PeerTrust, opts ...func(*relay.Server)) usageRelay {
	t.Helper()
	sink := &usageSink{}
	sinkSrv := httptest.NewServer(sink)
	t.Cleanup(sinkSrv.Close)
	m, err := meter.New(meter.Config{Name: "relay", URL: sinkSrv.URL})
	require.NoError(t, err)
	addr, srv := startAuthRelay(t, authorize, trust, append(opts, func(s *relay.Server) { s.Meter = m })...)
	return usageRelay{addr: addr, srv: srv, meter: m, sink: sink}
}

// flushed sends r's pending records and returns every record its sink got.
func (r usageRelay) flushed(ctx context.Context) ([]usage.Record, error) {
	if err := r.meter.Flush(ctx); err != nil {
		return nil, err
	}
	return r.sink.all(), nil
}

// TestRelay_UsageAcrossAChain runs a tenant's publisher on one relay and its
// viewer on another, the two peered: a viewer of b watches a broadcast
// published on a, which b subscribes to over the peer link. Each session is
// reported once, by the relay it connected to, under the tenant's key; the
// link between the relays is a peer session, reported by neither. So a chain
// of relays bills a tenant no more than one relay would.
func TestRelay_UsageAcrossAChain(t *testing.T) {
	const path = moqt.BroadcastPath("/live/cam")
	tenant, err := token.GenerateKey("/live/")
	require.NoError(t, err)
	verifier := verifierFor(t, tenant.Public())
	sign := func(g token.Grant) string {
		tok, err := token.Sign(tenant, g, time.Minute)
		require.NoError(t, err)
		return tok
	}
	ca := newTestCA(t)
	aCert, bCert := ca.issue(t, "relay-a", true), ca.issue(t, "relay-b", true)
	b := startUsageRelay(t, verifier.Authorize, ca.trust(t, &bCert))
	a := startUsageRelay(t, verifier.Authorize, ca.trust(t, &aCert), func(s *relay.Server) {
		s.Config.Peers = []relay.Peer{{Address: b.addr}}
	})
	go func() { _ = a.srv.ConnectPeers(t.Context()) }() // not actionable: ends with the test

	publishOver(t, a.srv, "https://"+a.addr+"/?jwt="+sign(token.Grant{Root: "/live/", Publish: []string{"/cam"}}), path)
	require.Eventually(t, routed(b.srv, path), 5*time.Second, 25*time.Millisecond,
		"a's broadcast should reach b over the peer link")
	viewer := dialOver(t, "https://"+b.addr+"/?jwt="+sign(token.Grant{Root: "/live/", Subscribe: []string{"/cam"}}), nil, moqt.NewTrackMux(0))
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	tr, err := viewer.Subscribe(ctx, path, testTrack, nil)
	require.NoError(t, err)
	_, err = tr.AcceptGroup(ctx)
	require.NoError(t, err, "the viewer on b receives a's broadcast")
	require.NoError(t, viewer.CloseWithError(moqt.NoError, "done"))

	// The viewer's bytes reach b's total once its session has ended.
	var bRecords []usage.Record
	require.Eventually(t, func() bool {
		records, err := b.flushed(ctx)
		if err != nil {
			return false
		}
		bRecords = records
		for _, rec := range records {
			if rec.Type == usage.Viewers && rec.Metrics[usage.EgressBytes] > 0 {
				return true
			}
		}
		return false
	}, 5*time.Second, 50*time.Millisecond, "b reported no viewer total")
	aRecords, err := a.flushed(ctx)
	require.NoError(t, err)

	typesOf := func(records []usage.Record) map[usage.Type]int {
		out := map[usage.Type]int{}
		for _, rec := range records {
			assert.Equal(t, tenant.ID, rec.KID, "only the tenant's sessions are reported, never the peer link")
			assert.NoError(t, rec.Validate())
			out[rec.Type]++
		}
		return out
	}
	assert.Equal(t, map[usage.Type]int{usage.SessionOpen: 1}, typesOf(aRecords),
		"a reports the publisher alone: b's subscription over the link is not a viewer")
	// b sends its running total each time it has grown: once as the viewer
	// connects, and again with its bytes if a flush came between.
	bTypes := typesOf(bRecords)
	assert.Equal(t, len(bRecords), bTypes[usage.Viewers],
		"b reports the viewer alone: a's broadcast over the link is not a publisher")
	assert.Equal(t, int64(1), bRecords[len(bRecords)-1].Metrics[usage.ViewerSessions],
		"the peer link is not a viewer session")
	assert.NotEqual(t, aRecords[0].Run, bRecords[0].Run, "each relay names its own run")
}

// Viewers whose link is cut are drops, over WebTransport as over native QUIC.
// A WebTransport session learns of the loss in one of two ways, by chance, so
// several viewers are cut at once.
func TestRelay_ViewerDrops(t *testing.T) {
	const viewers = 12
	key, err := token.GenerateKey("/live/")
	require.NoError(t, err)
	tok, err := token.Sign(key, token.Grant{Root: "/live/", Subscribe: []string{"/cam"}}, time.Minute)
	require.NoError(t, err)

	for name, scheme := range map[string]string{"WebTransport": "https://", "native QUIC": "moqt://"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := startUsageRelay(t, verifierFor(t, key.Public()).Authorize, nil)
			link := &fakeDroppableConn{PacketConn: listenUDP(t)}
			tr := &quic.Transport{Conn: link}
			t.Cleanup(func() { _ = tr.Close() }) // not actionable: cleanup
			dialer := &moqt.Dialer{TLSConfig: testClientTLS(), Transport: tr, QUICConfig: &quic.Config{
				EnableDatagrams: true, KeepAlivePeriod: 250 * time.Millisecond, MaxIdleTimeout: time.Second,
			}}
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			for range viewers {
				_, err := dialer.Dial(ctx, scheme+r.addr+"/?jwt="+tok, moqt.NewTrackMux(0))
				require.NoError(t, err)
			}

			// reported is the last total the relay sent of metric.
			reported := func(metric string) int64 {
				records, err := r.flushed(ctx)
				if err != nil || len(records) == 0 {
					return -1
				}
				return records[len(records)-1].Metrics[metric]
			}
			// Dial returns before the relay has admitted a native session.
			require.EventuallyWithT(t, func(c *assert.CollectT) {
				assert.Equal(c, int64(viewers), reported(usage.ViewerSessions))
			}, 5*time.Second, 50*time.Millisecond)

			link.down.Store(true)

			assert.EventuallyWithT(t, func(c *assert.CollectT) {
				assert.Equal(c, int64(viewers), reported(usage.ViewerDrops))
			}, 20*time.Second, 100*time.Millisecond)
		})
	}
}

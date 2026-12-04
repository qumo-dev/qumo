package relay

import (
	"fmt"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
	"github.com/qumo-dev/gomoqt/moqt"
	"github.com/qumo-dev/gomoqt/transport"
	"github.com/stretchr/testify/assert"
)

// metricHasLabelValue reports whether any sample collected from c carries the
// given label value. It observes the metric without mutating it, so it can
// assert that a specific series was deleted even when the same (process-global)
// metric vec carries unrelated samples left by sibling tests.
func metricHasLabelValue(tb testing.TB, c prometheus.Collector, value string) bool {
	tb.Helper()
	ch := make(chan prometheus.Metric, 64)
	go func() {
		c.Collect(ch)
		close(ch)
	}()
	for m := range ch {
		var pb dto.Metric
		if m.Write(&pb) != nil {
			continue
		}
		for _, l := range pb.GetLabel() {
			if l.GetValue() == value {
				return true
			}
		}
	}
	return false
}

var _ connStatsProvider = (*fakeConnStatsProvider)(nil)

type fakeConnStatsProvider struct {
	stats transport.ConnectionStats
}

func (f *fakeConnStatsProvider) ConnectionStats() transport.ConnectionStats {
	return f.stats
}

func TestSampleConnStats(t *testing.T) {
	addr := "192.0.2.1:1234"
	provider := &fakeConnStatsProvider{
		stats: transport.ConnectionStats{
			SmoothedRTT: 42 * time.Millisecond,
			PacketsSent: 100,
			PacketsLost: 5,
		},
	}
	t.Cleanup(func() {
		metricConnSmoothedRTT.DeleteLabelValues(addr)
		metricConnPacketLossRate.DeleteLabelValues(addr)
	})

	// sampleConnStats is a single synchronous snapshot — the sampler goroutine
	// calls it once per tick, so it needs no timers or bubble to exercise.
	sampleConnStats(provider, addr)

	assert.Equal(t, 42.0, testutil.ToFloat64(metricConnSmoothedRTT.WithLabelValues(addr)))
	assert.Equal(t, 0.05, testutil.ToFloat64(metricConnPacketLossRate.WithLabelValues(addr)))
}

// TestStatsSampler_ConnLifecycle exercises register → sample → deregister → reap
// for a native-QUIC connection. removeConn only queues the deletion; the series
// is dropped by reapDeleted (which the run loop calls after each sweep).
func TestStatsSampler_ConnLifecycle(t *testing.T) {
	addr := "192.0.2.9:1234"
	s := &statsSampler{}
	provider := &fakeConnStatsProvider{
		stats: transport.ConnectionStats{SmoothedRTT: 7 * time.Millisecond, PacketsSent: 10, PacketsLost: 1},
	}

	s.addConn(addr, provider)
	s.sample()
	assert.Equal(t, 7.0, testutil.ToFloat64(metricConnSmoothedRTT.WithLabelValues(addr)))

	s.removeConn(addr)
	s.reapDeleted()
	assert.False(t, metricHasLabelValue(t, metricConnSmoothedRTT, addr),
		"conn RTT series for %s should be deleted after removeConn+reap", addr)
	assert.False(t, metricHasLabelValue(t, metricConnPacketLossRate, addr),
		"conn loss-rate series for %s should be deleted after removeConn+reap", addr)
}

// TestStatsSampler_ReapSkipsReRegistered verifies the reap is a no-op when the
// same addr was re-registered before the reap ran (ephemeral-port reuse): the
// new owner's series must survive.
func TestStatsSampler_ReapSkipsReRegistered(t *testing.T) {
	addr := "192.0.2.10:1234"
	s := &statsSampler{}
	t.Cleanup(func() {
		metricConnSmoothedRTT.DeleteLabelValues(addr)
		metricConnPacketLossRate.DeleteLabelValues(addr)
	})
	provider := &fakeConnStatsProvider{
		stats: transport.ConnectionStats{SmoothedRTT: 5 * time.Millisecond, PacketsSent: 10, PacketsLost: 1},
	}

	// Old conn departs (queues a reap), then a new conn reuses the same addr and
	// is sampled — all before the reap runs.
	s.removeConn(addr)
	s.addConn(addr, provider)
	s.sample()
	s.reapDeleted()

	assert.True(t, metricHasLabelValue(t, metricConnSmoothedRTT, addr),
		"re-registered conn series for %s must survive the stale reap", addr)
}

// TestStatsSampler_NilSafe verifies every sampler method (and the sweep) is a
// no-op on a nil receiver, so a Server or trackDistributor built without a
// sampler never panics.
func TestStatsSampler_NilSafe(t *testing.T) {
	var s *statsSampler
	assert.NotPanics(t, func() {
		s.addConn("a", nil)
		s.removeConn("a")
		s.addSession("a", nil)
		s.removeSession("a")
		s.addTrack("t", nil)
		s.removeTrack("t")
		s.sample()
		s.reapDeleted()
	})
}

var _ sessionStatsProvider = (*fakeSessionStatsProvider)(nil)

type fakeSessionStatsProvider struct {
	stats moqt.SessionStats
}

func (f *fakeSessionStatsProvider) Stats() moqt.SessionStats {
	return f.stats
}

// TestStatsSampler_SessionLifecycle exercises register → sample → deregister for
// a session, asserting removeSession drops all three series, the RTT histogram
// included.
func TestStatsSampler_SessionLifecycle(t *testing.T) {
	addr := "192.0.2.3:5555"
	s := &statsSampler{}
	provider := &fakeSessionStatsProvider{
		stats: moqt.SessionStats{RTT: 12 * time.Millisecond, EstimatedBitrate: 900000},
	}

	s.addSession(addr, provider)
	s.sample()
	assert.Equal(t, 12.0, testutil.ToFloat64(metricSessionRTTMilliseconds.WithLabelValues(addr)))
	assert.Equal(t, 900000.0, testutil.ToFloat64(metricSessionEstimatedBitrate.WithLabelValues(addr)))

	s.removeSession(addr)
	s.reapDeleted()
	assert.False(t, metricHasLabelValue(t, metricSessionRTTMilliseconds, addr),
		"session RTT series for %s should be deleted after removeSession+reap", addr)
	assert.False(t, metricHasLabelValue(t, metricSessionEstimatedBitrate, addr),
		"session bitrate series for %s should be deleted after removeSession+reap", addr)
	assert.False(t, metricHasLabelValue(t, metricSessionRTTHistogram, addr),
		"session RTT histogram series for %s should be deleted after removeSession+reap", addr)
}

// TestStatsSampler_ConcurrentSampleAndDeregister is the regression guard for the
// resurrection race: with sampling on one goroutine and deregistration on
// others, a series deleted inline would be re-created by a concurrent Set and
// leak. Because deletion is deferred onto the sampler goroutine (reapDeleted),
// after a final sweep+reap every departed series must be gone. Run under -race.
func TestStatsSampler_ConcurrentSampleAndDeregister(t *testing.T) {
	s := &statsSampler{}
	const n = 200
	addrs := make([]string, n)
	for i := range addrs {
		addr := fmt.Sprintf("198.51.100.1:%d", 10000+i)
		addrs[i] = addr
		s.addSession(addr, &fakeSessionStatsProvider{stats: moqt.SessionStats{RTT: 10 * time.Millisecond}})
	}
	t.Cleanup(func() {
		for _, addr := range addrs {
			metricSessionRTTMilliseconds.DeleteLabelValues(addr)
			metricSessionEstimatedBitrate.DeleteLabelValues(addr)
			metricSessionRTTHistogram.DeleteLabelValues(addr)
		}
	})

	var wg sync.WaitGroup
	// One goroutine sweeps repeatedly (the sampler's role); others deregister.
	wg.Go(func() {
		for range 50 {
			s.sample()
			s.reapDeleted()
		}
	})
	for _, addr := range addrs {
		wg.Go(func() {
			s.removeSession(addr)
		})
	}
	wg.Wait()

	// All entities departed; a final sweep+reap must clear every series.
	s.sample()
	s.reapDeleted()
	for _, addr := range addrs {
		assert.False(t, metricHasLabelValue(t, metricSessionRTTMilliseconds, addr),
			"session RTT series for %s must not survive deregistration", addr)
	}
}

func TestStatsSampler_QoSSummaryGauges(t *testing.T) {
	tests := map[string]struct {
		conns       []transport.ConnectionStats
		sessions    []moqt.SessionStats
		wantLoss    float64
		wantLossNaN bool
		wantRTT     float64
		wantRTTNaN  bool
	}{
		"empty registries yield NaN": {
			wantLossNaN: true,
			wantRTTNaN:  true,
		},
		"zero packets and zero RTT are ignored": {
			conns:       []transport.ConnectionStats{{PacketsSent: 0, PacketsLost: 5}},
			sessions:    []moqt.SessionStats{{RTT: 0}},
			wantLossNaN: true,
			wantRTTNaN:  true,
		},
		"single conn and session": {
			conns:    []transport.ConnectionStats{{PacketsSent: 200, PacketsLost: 6}},
			sessions: []moqt.SessionStats{{RTT: 25 * time.Millisecond}},
			wantLoss: 0.03,
			wantRTT:  0.025,
		},
		"packet-weighted loss and 20 sessions nearest-rank p95": {
			conns: []transport.ConnectionStats{
				// Unweighted mean would be (0.01 + 11/300)/2 = 0.0233; weighted is 12/400 = 0.03.
				{PacketsSent: 100, PacketsLost: 1},
				{PacketsSent: 300, PacketsLost: 11},
				{PacketsSent: 0, PacketsLost: 99},
			},
			sessions: func() []moqt.SessionStats {
				// 20 positive RTTs (10ms..200ms step 10ms) plus one 0ms session ignored.
				// Nearest-rank p95 across 20 values: ceil(0.95*20) = 19th -> 190ms.
				out := make([]moqt.SessionStats, 0, 21)
				for i := 20; i >= 1; i-- {
					out = append(out, moqt.SessionStats{RTT: time.Duration(i*10) * time.Millisecond})
				}
				out = append(out, moqt.SessionStats{RTT: 0})
				return out
			}(),
			wantLoss: 0.03,
			wantRTT:  0.19,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			s := &statsSampler{}
			var cleanupConns, cleanupSessions []string
			for i, cs := range tt.conns {
				addr := fmt.Sprintf("198.51.100.10:%d", 2000+i)
				cleanupConns = append(cleanupConns, addr)
				s.addConn(addr, &fakeConnStatsProvider{stats: cs})
			}
			for i, ss := range tt.sessions {
				addr := fmt.Sprintf("198.51.100.11:%d", 3000+i)
				cleanupSessions = append(cleanupSessions, addr)
				s.addSession(addr, &fakeSessionStatsProvider{stats: ss})
			}
			t.Cleanup(func() {
				for _, addr := range cleanupConns {
					s.removeConn(addr)
				}
				for _, addr := range cleanupSessions {
					s.removeSession(addr)
				}
				s.sample()
				s.reapDeleted()
			})

			s.sample()

			gotLoss := testutil.ToFloat64(metricConnPacketLossRatio)
			if tt.wantLossNaN {
				assert.True(t, math.IsNaN(gotLoss), "expected NaN loss ratio, got %v", gotLoss)
			} else {
				assert.InDelta(t, tt.wantLoss, gotLoss, 1e-9)
			}

			gotRTT := testutil.ToFloat64(metricSessionRTTP95Seconds)
			if tt.wantRTTNaN {
				assert.True(t, math.IsNaN(gotRTT), "expected NaN p95 RTT, got %v", gotRTT)
			} else {
				assert.InDelta(t, tt.wantRTT, gotRTT, 1e-9)
			}
		})
	}

	// Verify explicit non-NaN -> NaN transition once active entities depart.
	s := &statsSampler{}
	s.addConn("198.51.100.20:4000", &fakeConnStatsProvider{stats: transport.ConnectionStats{PacketsSent: 50, PacketsLost: 1}})
	s.addSession("198.51.100.21:4001", &fakeSessionStatsProvider{stats: moqt.SessionStats{RTT: 15 * time.Millisecond}})
	s.sample()
	assert.False(t, math.IsNaN(testutil.ToFloat64(metricConnPacketLossRatio)))
	assert.False(t, math.IsNaN(testutil.ToFloat64(metricSessionRTTP95Seconds)))

	s.removeConn("198.51.100.20:4000")
	s.removeSession("198.51.100.21:4001")
	s.sample()
	s.reapDeleted()
	assert.True(t, math.IsNaN(testutil.ToFloat64(metricConnPacketLossRatio)))
	assert.True(t, math.IsNaN(testutil.ToFloat64(metricSessionRTTP95Seconds)))
}

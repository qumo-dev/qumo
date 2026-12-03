package relay

import (
	"context"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/qumo-dev/gomoqt/moqt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestRelayHandler(ctx context.Context) *relayHandler {
	ann, _ := moqt.NewAnnouncement(ctx, "/test")
	ctx, cancel := context.WithCancel(ctx)
	// minimal moqt.Session to satisfy non-nil constraints
	sess := &moqt.Session{}
	return &relayHandler{
		announcement: ann,
		session:      sess,
		tracks:       newTrackManager(0, nil),
		nodeID:       "test-node",
		ctx:          ctx,
		cancel:       cancel,
	}
}

func TestTrackDistributor_ByteCounters(t *testing.T) {
	// Use a unique trackID per run so parallel tests don't share counter state.
	nodeID := fmt.Sprintf("node-%d", time.Now().UnixNano())
	trackID := "[" + nodeID + "]/live/cam1/video"

	dist := newTrackDistributor(newTrackManager(0, nil), trackID, nil)
	defer close(dist.done)

	// The counters are wired to the Prometheus metric of the track's label.
	dist.ingressCounter.Add(200)
	dist.ingressCounter.Add(100)
	dist.egressCounter.Add(150)

	assert.Equal(t, 300.0, testutil.ToFloat64(metricRelayIngressBytesTotal.WithLabelValues(trackID)))
	assert.Equal(t, 150.0, testutil.ToFloat64(metricRelayEgressBytesTotal.WithLabelValues(trackID)))
}

// A subscriber that opened the upstream subscription starts at the oldest
// group the ring holds: ingest may have reserved several groups, in any
// sequence order, before its egress starts. A subscriber joining a running
// track starts at the newest. startPosition is the position just before the
// first group delivered.
func TestTrackDistributor_StartPosition(t *testing.T) {
	tests := map[string]struct {
		reserved  []moqt.GroupSequence
		fromStart bool
		want      ringPosition
	}{
		"opener, empty ring":                  {fromStart: true, want: 0},
		"joiner, empty ring":                  {fromStart: false, want: 0},
		"opener, groups arrived out of order": {reserved: []moqt.GroupSequence{9, 8, 7}, fromStart: true, want: 0},
		"joiner, groups arrived out of order": {reserved: []moqt.GroupSequence{9, 8, 7}, fromStart: false, want: 2},
		"opener, ring wrapped":                {reserved: []moqt.GroupSequence{1, 2, 3, 4, 5, 6}, fromStart: true, want: 2},
		"joiner, ring wrapped":                {reserved: []moqt.GroupSequence{1, 2, 3, 4, 5, 6}, fromStart: false, want: 5},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			d := newTrackDistributor(newTrackManager(4, nil), "[test-node]/test/video", nil)
			defer d.fillWg.Wait()
			defer close(d.fillJobs)
			for _, seq := range tt.reserved {
				d.ring.reserve(seq)
			}

			assert.Equal(t, tt.want, d.startPosition(tt.fromStart))
		})
	}
}

// ============================================================================
// RelayHandler Tests - subscribe() does not hold mu
// ============================================================================

// TestRelayHandler_ConcurrentSubscribe verifies that subscribe() can be called
// concurrently without deadlock. This is a regression test for a bug where
// ServeTrack held a mutex during subscribe(), which performs a blocking network
// round-trip. A second ServeTrack call (e.g. for "video" while "video.meta" was
// subscribing) would block on the same mutex, causing a deadlock.
func TestRelayHandler_ConcurrentSubscribe(t *testing.T) {
	h := newTestRelayHandler(t.Context())

	// Pre-fill distributors to avoid real Session.Subscribe calls
	const numTracks = 10
	for i := range numTracks {
		name := moqt.TrackName(fmt.Sprintf("track-%d", i))
		trackID := "[test-node]/test/" + string(name)
		d := newTrackDistributor(h.tracks, trackID, nil)
		defer close(d.done)
		h.tracks.store(trackID, d)
	}

	done := make(chan struct{}, numTracks)

	for i := range numTracks {
		go func() {
			defer func() { done <- struct{}{} }()
			name := moqt.TrackName(fmt.Sprintf("track-%d", i))

			// Should hit the cache and return immediately
			up, err := h.subscribe(name)
			assert.NoError(t, err)
			assert.NotNil(t, up.d)
			assert.False(t, up.opened, "a cached distributor was not opened by this call")
		}()
	}

	// All goroutines must finish within 1 second; a deadlock would hang.
	timeout := time.After(1 * time.Second)
	for range numTracks {
		select {
		case <-done:
		case <-timeout:
			t.Fatal("Deadlock detected: concurrent subscribe calls blocked")
		}
	}
}

// remove deletes a track's distributor only if it is still the one stored, so
// a distributor that ended cannot evict the one that replaced it.
func TestTrackManager_Remove(t *testing.T) {
	const trackID = "[test-node]/test/video"
	tm := newTrackManager(0, nil)
	stale := newTrackDistributor(tm, trackID, nil)
	defer close(stale.done)
	current := newTrackDistributor(tm, trackID, nil)
	defer close(current.done)
	tm.store(trackID, current)

	tm.remove(trackID, stale)

	got, ok := tm.load(trackID)
	require.True(t, ok, "another distributor's removal leaves it")
	assert.Same(t, current, got)

	tm.remove(trackID, current)

	_, ok = tm.load(trackID)
	assert.False(t, ok, "its own removal deletes it")
}

// ============================================================================
// RouteStats Tests
// ============================================================================

// TestRelayHandler_TrackInfo_UseCases tests TrackInfo's cache hit, that it
// answers for the announcement's path alone, and the handler states in which
// it answers nothing without asking upstream.
func TestRelayHandler_TrackInfo_UseCases(t *testing.T) {
	t.Run("CacheHit", func(t *testing.T) {
		h := newTestRelayHandler(context.Background())
		expected := moqt.PublishInfo{
			Priority:  128,
			MaxAge:    2 * time.Second,
			Timescale: 1_000_000,
		}
		h.trackInfoCache.Store(moqt.TrackName("video"), expected)

		info, ok := h.TrackInfo("/test", "video")
		assert.True(t, ok)
		assert.Equal(t, expected, info)
	})

	t.Run("OtherPath", func(t *testing.T) {
		h := newTestRelayHandler(context.Background())
		h.trackInfoCache.Store(moqt.TrackName("video"), moqt.PublishInfo{Priority: 128})

		_, ok := h.TrackInfo("/other", "video")
		assert.False(t, ok, "the cache answers for the announcement's path alone")
	})

	t.Run("NilSession", func(t *testing.T) {
		h := newTestRelayHandler(context.Background())
		h.session = nil

		_, ok := h.TrackInfo("/test", "video")
		assert.False(t, ok)
	})

	t.Run("NilAnnouncement", func(t *testing.T) {
		h := newTestRelayHandler(context.Background())
		h.announcement = nil

		_, ok := h.TrackInfo("/test", "video")
		assert.False(t, ok)
	})

	t.Run("InactiveAnnouncement", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		ann, _ := moqt.NewAnnouncement(ctx, "/test")
		cancel() // closes announcement

		h := &relayHandler{
			announcement: ann,
			session:      &moqt.Session{},
			tracks:       newTrackManager(0, nil),
			ctx:          context.Background(),
		}

		_, ok := h.TrackInfo("/test", "video")
		assert.False(t, ok)
	})

	t.Run("CancelledContext", func(t *testing.T) {
		h := newTestRelayHandler(context.Background())
		h.cancel() // the announcement stays active

		_, ok := h.TrackInfo("/test", "video")
		assert.False(t, ok)
	})
}

// TestRelayHandler_RouteStats_LocalAnnouncement confirms that a locally created
// announcement (no forwarding) on a session with no stats yet reports no hops,
// bitrate or RTT.
func TestRelayHandler_RouteStats_LocalAnnouncement(t *testing.T) {
	h := newTestRelayHandler(context.Background())

	rs := h.RouteStats()

	assert.Equal(t, 0, rs.Hops)
	assert.Equal(t, uint64(0), rs.EstimatedBitrate)
	assert.Equal(t, time.Duration(0), rs.RTT)
}

// ============================================================================
// trackDistributor byte counters
// ============================================================================

// TestTrackDistributor_IngressCounter verifies that processGroup adds the
// group's bytes to the Prometheus ingress counter.
func TestTrackDistributor_IngressCounter(t *testing.T) {
	trackID := fmt.Sprintf("[ingress-node-%d]/live/test/video", time.Now().UnixNano())
	dist := newTrackDistributor(newTrackManager(0, nil), trackID, nil)
	t.Cleanup(func() { close(dist.done) })

	payload := []byte("hello-world") // 11 bytes
	src := &fakeFrameSource{frames: [][]byte{payload}}

	ok := dist.processGroup(context.Background(), moqt.GroupSequence(1), src)
	require.True(t, ok)
	// processGroup dispatches to a worker; close the job channel and wait so the
	// fill completes before asserting on the counter.
	close(dist.fillJobs)
	dist.fillWg.Wait()

	assert.Equal(t, float64(len(payload)),
		testutil.ToFloat64(metricRelayIngressBytesTotal.WithLabelValues(trackID)))
}

// ============================================================================
// trackDistributor.processGroup semaphore tests
// ============================================================================

// TestTrackDistributor_ProcessGroup_SemaphoreLimitsConcurrency verifies that
// processGroup blocks (worker-pool-full) when MaxGroupFillsInFlight fill jobs
// are already in flight, and resumes as soon as a worker slot is released.
// Uses testing/synctest for deterministic goroutine scheduling.
func TestTrackDistributor_ProcessGroup_SemaphoreLimitsConcurrency(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const limit = 2
		orig := MaxGroupFillsInFlight
		t.Cleanup(func() { MaxGroupFillsInFlight = orig })
		MaxGroupFillsInFlight = limit

		dist := newTrackDistributor(newTrackManager(0, nil), "test/sem", nil)
		t.Cleanup(func() { close(dist.done) }) // release egress waiters
		require.Equal(t, limit, cap(dist.fillSem), "fillSem capacity must equal MaxGroupFillsInFlight")

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		// Each slow source blocks the worker for 1 hour of synctest time, keeping
		// its backpressure slot occupied so we can observe the full-pool block.
		slowSrc := func() frameSource {
			return &fakeSlowFrameSource{
				frames: [][]byte{[]byte("x")},
				delay:  1 * time.Hour,
			}
		}

		// Spin up `limit` groups — all should be accepted without blocking.
		for i := range limit {
			ok := dist.processGroup(ctx, moqt.GroupSequence(i+1), slowSrc())
			require.True(t, ok, "processGroup should succeed while under the limit")
		}

		// All worker slots are now occupied. A further processGroup call must block.
		blocked := make(chan struct{})
		accepted := make(chan struct{})
		go func() {
			close(blocked)
			ok := dist.processGroup(ctx, moqt.GroupSequence(limit+1), slowSrc())
			if ok {
				close(accepted)
			}
		}()

		<-blocked
		synctest.Wait()

		// Verify it is still blocked (accepted not closed).
		select {
		case <-accepted:
			t.Fatal("processGroup should be blocked when the worker pool is full")
		default:
		}

		// Advance time past the slow-source delay to let one fill complete, which
		// frees a worker slot and unblocks the waiting processGroup.
		time.Sleep(2 * time.Hour)
		synctest.Wait()

		select {
		case <-accepted:
		default:
			t.Fatal("processGroup should have unblocked after a worker slot was released")
		}

		// Drain remaining workers: close the job channel so workers exit their
		// range loop, then advance time past the slow sources so in-flight fills
		// complete and the workers can exit.
		cancel()
		close(dist.fillJobs)
		time.Sleep(2 * time.Hour)
		synctest.Wait()
	})
}

// TestTrackDistributor_ProcessGroup_CtxCancelUnblocks verifies that a
// processGroup call blocked on a full worker pool returns false when its
// context is cancelled.
func TestTrackDistributor_ProcessGroup_CtxCancelUnblocks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		orig := MaxGroupFillsInFlight
		t.Cleanup(func() { MaxGroupFillsInFlight = orig })
		MaxGroupFillsInFlight = 1

		dist := newTrackDistributor(newTrackManager(0, nil), "test/cancel", nil)
		t.Cleanup(func() { close(dist.done) }) // release egress waiters

		ctx, cancel := context.WithCancel(context.Background())

		// Fill the single worker slot with a job that blocks.
		holdSrc := &fakeSlowFrameSource{
			frames: [][]byte{[]byte("x")},
			delay:  1 * time.Hour,
		}
		ok := dist.processGroup(ctx, moqt.GroupSequence(1), holdSrc)
		require.True(t, ok)

		// Second call must block on the full worker pool.
		result := make(chan bool, 1)
		go func() {
			result <- dist.processGroup(ctx, moqt.GroupSequence(2), &fakeFrameSource{frames: [][]byte{[]byte("y")}})
		}()

		synctest.Wait()

		// Cancel the context — the blocked processGroup must return false.
		cancel()
		synctest.Wait()

		select {
		case got := <-result:
			assert.False(t, got, "processGroup must return false on ctx cancellation")
		default:
			t.Fatal("processGroup did not return after ctx cancel")
		}

		// Advance time past the slow source so the worker's fill completes and it
		// exits cleanly (no deadlock/leak on exit).
		close(dist.fillJobs)
		time.Sleep(2 * time.Hour)
		synctest.Wait()
	})
}

// ============================================================================
// compareRoutes Tests
// ============================================================================

func TestCompareRoutes(t *testing.T) {
	type testCase struct {
		candidate RouteStats
		current   RouteStats
		want      bool
	}
	tests := map[string]testCase{
		"fewer hops wins regardless of RTT": {
			candidate: RouteStats{Alive: true, Hops: 1, RTT: 100},
			current:   RouteStats{Alive: true, Hops: 2, RTT: 10},
			want:      true,
		},
		"more hops loses regardless of RTT": {
			candidate: RouteStats{Alive: true, Hops: 3, RTT: 1},
			current:   RouteStats{Alive: true, Hops: 2, RTT: 999},
			want:      false,
		},
		"equal hops: higher bitrate wins over lower RTT": {
			candidate: RouteStats{Alive: true, Hops: 2, EstimatedBitrate: 10_000_000, RTT: 80},
			current:   RouteStats{Alive: true, Hops: 2, EstimatedBitrate: 5_000_000, RTT: 20},
			want:      true,
		},
		"equal hops and bitrate: lower RTT wins": {
			candidate: RouteStats{Alive: true, Hops: 2, EstimatedBitrate: 5_000_000, RTT: 20 * time.Millisecond},
			current:   RouteStats{Alive: true, Hops: 2, EstimatedBitrate: 5_000_000, RTT: 50 * time.Millisecond},
			want:      true,
		},
		"equal hops: higher RTT loses": {
			candidate: RouteStats{Alive: true, Hops: 2, RTT: 80 * time.Millisecond},
			current:   RouteStats{Alive: true, Hops: 2, RTT: 50 * time.Millisecond},
			want:      false,
		},
		"equal hops: zero bitrate/RTT keeps existing route": {
			candidate: RouteStats{Alive: true, Hops: 2},
			current:   RouteStats{Alive: true, Hops: 2, EstimatedBitrate: 5_000_000, RTT: 50 * time.Millisecond},
			want:      false,
		},
		// Hysteresis: 5.5Mbps vs 5Mbps = 10% improvement, below 20% margin.
		"equal hops: small bitrate improvement keeps current (hysteresis)": {
			candidate: RouteStats{Alive: true, Hops: 2, EstimatedBitrate: 5_500_000},
			current:   RouteStats{Alive: true, Hops: 2, EstimatedBitrate: 5_000_000},
			want:      false,
		},
		// Hysteresis: 2ms RTT improvement is below 5ms absolute threshold.
		"equal hops: tiny RTT improvement keeps current (hysteresis)": {
			candidate: RouteStats{Alive: true, Hops: 2, RTT: 48 * time.Millisecond},
			current:   RouteStats{Alive: true, Hops: 2, RTT: 50 * time.Millisecond},
			want:      false,
		},
		// Hysteresis: 6ms RTT improvement clears absolute threshold (OR gate) even
		// though 44/50=0.88 does not clear the 0.8 relative threshold.
		"equal hops: absolute RTT improvement wins with OR gate": {
			candidate: RouteStats{Alive: true, Hops: 2, RTT: 44 * time.Millisecond},
			current:   RouteStats{Alive: true, Hops: 2, RTT: 50 * time.Millisecond},
			want:      true,
		},
		// Hysteresis: 105ms→100ms clears absolute (5ms) but not relative (4.8%).
		// OR gate still accepts because the absolute threshold is met.
		"equal hops: high-RTT route with small absolute improvement wins via OR gate": {
			candidate: RouteStats{Alive: true, Hops: 2, RTT: 100 * time.Millisecond},
			current:   RouteStats{Alive: true, Hops: 2, RTT: 105 * time.Millisecond},
			want:      true,
		},
		// Hysteresis: 4ms vs 8ms clears relative (0.5 <= 0.8) but not absolute (4ms < 5ms).
		// OR gate still accepts because the relative threshold is met.
		"equal hops: relative RTT improvement wins via OR gate": {
			candidate: RouteStats{Alive: true, Hops: 2, RTT: 4 * time.Millisecond},
			current:   RouteStats{Alive: true, Hops: 2, RTT: 8 * time.Millisecond},
			want:      true,
		},
		// Bitrate at exactly 1.2x margin: 6Mbps / 5Mbps = 1.2, should win.
		"equal hops: bitrate at margin boundary wins": {
			candidate: RouteStats{Alive: true, Hops: 2, EstimatedBitrate: 6_000_000},
			current:   RouteStats{Alive: true, Hops: 2, EstimatedBitrate: 5_000_000},
			want:      true,
		},
		// Bitrate just below 1.2x margin: 5.99Mbps / 5Mbps ~ 1.198, should lose.
		"equal hops: bitrate just below margin loses": {
			candidate: RouteStats{Alive: true, Hops: 2, EstimatedBitrate: 5_990_000},
			current:   RouteStats{Alive: true, Hops: 2, EstimatedBitrate: 5_000_000},
			want:      false,
		},
		// Candidate has lower bitrate: decisionInferiorBitrate path.
		"equal hops: lower bitrate loses": {
			candidate: RouteStats{Alive: true, Hops: 2, EstimatedBitrate: 3_000_000},
			current:   RouteStats{Alive: true, Hops: 2, EstimatedBitrate: 5_000_000},
			want:      false,
		},
		// Both routes have zero RTT: decisionEqualOrUnknown.
		"equal hops: both RTT zero keeps existing": {
			candidate: RouteStats{Alive: true, Hops: 2},
			current:   RouteStats{Alive: true, Hops: 2},
			want:      false,
		},

		// Alive dominates all quality metrics.
		"alive candidate beats dead current regardless of hops": {
			candidate: RouteStats{Alive: true, Hops: 5},
			current:   RouteStats{Alive: false, Hops: 1},
			want:      true,
		},
		"dead candidate loses to alive current regardless of hops": {
			candidate: RouteStats{Alive: false, Hops: 1},
			current:   RouteStats{Alive: true, Hops: 5},
			want:      false,
		},
		"both dead: keep existing route": {
			candidate: RouteStats{Alive: false, Hops: 1, RTT: 1},
			current:   RouteStats{Alive: false, Hops: 5, RTT: 999},
			want:      false,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			got := compareRoutes(tt.candidate, tt.current).accepted()
			assert.Equal(t, tt.want, got)
		})
	}
}

// ============================================================================
// RouteStats.Alive Tests
// ============================================================================

// TestRelayHandler_Alive_CancelledContext verifies Alive=false after ctx cancel.
func TestRelayHandler_Alive_CancelledContext(t *testing.T) {
	h := newTestRelayHandler(context.Background())

	assert.True(t, h.RouteStats().Alive, "should be alive before cancel")
	h.cancel()
	assert.False(t, h.RouteStats().Alive, "should be dead after cancel")
}

// TestRelayHandler_Alive_RetractedAnnouncement verifies Alive=false when
// the announcement is retracted (IsActive=false) even if the context is live.
func TestRelayHandler_Alive_RetractedAnnouncement(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Create an announcement then retract it via EndAnnouncementFunc.
	ann, end := moqt.NewAnnouncement(ctx, "/test")
	sess := &moqt.Session{}
	h := &relayHandler{
		announcement: ann,
		session:      sess,
		tracks:       newTrackManager(0, nil),
		ctx:          ctx,
		cancel:       cancel,
	}

	assert.True(t, h.RouteStats().Alive, "should be alive before retract")
	end() // retract the announcement
	<-ann.Done()
	assert.False(t, h.RouteStats().Alive, "should be dead after announcement retract")
}

// ============================================================================
// Drain Tests
// ============================================================================

// TestRelayHandler_Drain_ZeroTimeout verifies that Drain(0) cancels immediately.
func TestRelayHandler_Drain_ZeroTimeout(t *testing.T) {
	h := newTestRelayHandler(context.Background())
	require.True(t, h.RouteStats().Alive)

	h.Drain(0)

	// time.AfterFunc(0, ...) fires in a separate goroutine; give it a moment.
	assert.Eventually(t, func() bool {
		return !h.RouteStats().Alive
	}, 100*time.Millisecond, time.Millisecond, "Drain(0) should cancel context quickly")
}

// TestRelayHandler_Drain_WithTimeout verifies that Drain with a positive timeout
// leaves the handler alive initially and kills it after the delay.
func TestRelayHandler_Drain_WithTimeout(t *testing.T) {
	h := newTestRelayHandler(context.Background())

	h.Drain(50 * time.Millisecond)

	assert.True(t, h.RouteStats().Alive, "should still be alive immediately after Drain")

	assert.Eventually(t, func() bool {
		return !h.RouteStats().Alive
	}, 200*time.Millisecond, time.Millisecond, "handler should become dead after drain timeout")
}

// TestRelayHandler_Drain_Idempotent verifies multiple Drain calls don't panic
// and cancel is idempotent.
func TestRelayHandler_Drain_Idempotent(t *testing.T) {
	h := newTestRelayHandler(context.Background())

	require.NotPanics(t, func() {
		h.Drain(0)
		h.Drain(0)
		h.Drain(50 * time.Millisecond)
	})

	assert.Eventually(t, func() bool {
		return !h.RouteStats().Alive
	}, 100*time.Millisecond, time.Millisecond)
}

func BenchmarkEgressHistogramObserve(b *testing.B) {
	trackName := []byte("test-track-name")
	start := time.Now()

	b.Run("baseline", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			metricGroupDeliveryHistogram.WithLabelValues(string(trackName)).Observe(time.Since(start).Seconds())
		}
	})

	b.Run("optimized", func(b *testing.B) {
		trackNameStr := string(trackName)
		for i := 0; i < b.N; i++ {
			metricGroupDeliveryHistogram.WithLabelValues(trackNameStr).Observe(time.Since(start).Seconds())
		}
	})

	b.Run("prebound", func(b *testing.B) {
		observer := metricGroupDeliveryHistogram.WithLabelValues(string(trackName))
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			observer.Observe(time.Since(start).Seconds())
		}
	})
}

// redirectCache keeps a redirect per track name and, past
// maxCachedRedirects names, makes room for a new one by evicting another.
func TestRedirectCache_Store(t *testing.T) {
	var c redirectCache
	for i := range maxCachedRedirects {
		c.store(moqt.TrackName(fmt.Sprint(i)), moqt.Redirect{BroadcastPath: "/a"})
	}

	c.store("one too many", moqt.Redirect{BroadcastPath: "/b"})

	newest, ok := c.load("one too many")
	assert.True(t, ok, "a new name past the cap is stored")
	assert.Equal(t, moqt.BroadcastPath("/b"), newest.BroadcastPath)
	held := 0
	for i := range maxCachedRedirects {
		if _, ok := c.load(moqt.TrackName(fmt.Sprint(i))); ok {
			held++
		}
	}
	assert.Equal(t, maxCachedRedirects-1, held, "one older name is evicted")
	_, ok = c.load("never stored")
	assert.False(t, ok)
}

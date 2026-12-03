package relay

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/qumo-dev/gomoqt/moqt"
)

// newBenchHandler builds a relayHandler with a live Announcement for path. It
// stays independent of newRecoveryHandler on purpose: that helper's tb.Helper()
// locks the benchmark's mutex and walks the stack, which would add contention
// to the parallel benchmarks' timed loop that measure routeMu.
func newBenchHandler(path moqt.BroadcastPath) *relayHandler {
	ann, _ := moqt.NewAnnouncement(context.Background(), path)
	hctx, hcancel := context.WithCancel(context.Background())
	return &relayHandler{
		announcement: ann,
		session:      &moqt.Session{},
		tracks:       newTrackManager(0, nil),
		nodeID:       "bench",
		ctx:          hctx,
		cancel:       hcancel,
	}
}

// electAndInstall runs serveSession's routeMu-held election+install critical
// section for h.
func electAndInstall(s *Server, h *relayHandler) {
	s.routeMu.Lock()
	defer s.routeMu.Unlock()
	electAndInstallLocked(s, h)
}

// electAndInstallLocked mirrors serveSession's election+install for h, with
// routeMu held, and reports whether h was installed. Kept in lock-step with
// server.go; if serveSession's critical section changes, update this. Used only
// to drive a representative workload for contention benchmarking — it is not
// production code.
func electAndInstallLocked(s *Server, h *relayHandler) bool {
	if _, existing := s.TrackMux.TrackHandler(h.announcement.BroadcastPath()); existing != nil {
		if rr, ok := existing.(RouteReporter); ok {
			if !compareRoutes(h.RouteStats(), rr.RouteStats()).accepted() {
				s.retainRouteLocked(h)
				return false
			}
			if dr, ok := existing.(Drainable); ok {
				dr.Drain(DrainTimeout)
			}
		}
	}
	s.installRoute(h)
	return true
}

// BenchmarkRouteElection_Parallel drives the routeMu-held election+install
// critical section concurrently across DISTINCT paths (the cross-path
// contention case a global lock would serialize). Its purpose is to expose
// routeMu contention in a mutex profile, not to be a throughput trophy: each
// iteration creates a fresh Announcement (allocation that dominates wall time
// but does NOT touch routeMu), so ns/op is alloc-bound — read the
// -mutexprofile, not the absolute numbers, to judge routeMu.
//
// Findings (2026-07, 16-core win/amd64; SINGLE MACHINE, dev box — absolute
// numbers are not production-portable, only the relative contention ranking is):
//
//   - Under this SYNTHETIC max-churn harness (not a production workload), routeMu
//     is the top mutex-contention source (~100% of blocked time under
//     electAndInstall; mux.mu inside TrackMux.Announce does not register). This
//     shows routeMu is the lock that WOULD serialize; it does not characterize
//     production contention levels.
//   - Serialized ceiling ≈ 1/H. In the no-subscriber, no-displacement case
//     (BenchmarkRouteInstall_Sequential) H ≈ 1.5µs → ~670k installs/sec. This is
//     a LOWER BOUND on contention: production H is higher with peer fan-out
//     (BenchmarkRouteInstall_Fanout: H ≈ 1.4µs + ~15ns/subscriber, so ~2.4µs at
//     64 subscribers → ceiling ~420k installs/sec) and with displacement-driven
//     promotes (not measured).
//
// Conclusion (CONDITIONAL): routeMu was NOT DEMONSTRATED to be a bottleneck.
// The measured ceiling (~10⁵–10⁶ installs/sec, depending on fan-out) is far
// above any install rate ASSUMED here, but that rate was not measured and must
// be validated in production (qumo_relay_route_replacements_total, announce
// arrival rate) before relying on the headroom. This is "no evidence of a
// bottleneck under the assumed workload," not "provably safe at scale."
// Tripwire: revisit if the production route-install rate approaches ~10⁵/sec
// or a production mutex profile shows routeMu as a top contender.
//
//	Run: go test -run=^$ -bench=BenchmarkRouteElection_Parallel \
//	         -mutexprofile=mu.out -mutexprofilefraction=1 -cpu=1,8,16 -count=5
func BenchmarkRouteElection_Parallel(b *testing.B) {
	s := newRecoveryServer()
	var counter atomic.Uint64

	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			i := counter.Add(1)
			h := newBenchHandler(moqt.BroadcastPath(fmt.Sprintf("/bench/%d", i)))
			electAndInstall(s, h)
		}
	})
}

// BenchmarkRouteInstall_Sequential measures the routeMu critical-section cost
// per install (TrackHandler + installRoute→Announce) with the per-op
// Announcement allocation moved to untimed setup, so ns/op ≈ the hold time H.
// This is the NO-SUBSCRIBER, NO-DISPLACEMENT case (empty slot, zero peer
// AnnouncementWriters), so it is a LOWER BOUND on hold time, not a production
// figure: real hold time grows with peer fan-out (see BenchmarkRouteInstall_Fanout)
// and with displacement-driven promotes.
func BenchmarkRouteInstall_Sequential(b *testing.B) {
	s := newRecoveryServer()
	hs := make([]*relayHandler, b.N)
	for i := range hs {
		hs[i] = newBenchHandler(moqt.BroadcastPath(fmt.Sprintf("/seq/%d", i)))
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		electAndInstall(s, hs[i])
	}
}

// electAndInstallFanout runs electAndInstall's critical section and, when h is
// installed, performs N non-blocking channel sends UNDER routeMu, standing in
// for the per-subscriber fan-out that TrackMux.Announce performs for each attached AnnouncementWriter.
// gomoqt does not expose AnnouncementWriter registration to external packages
// (writers are constructed per-session via unexported newAnnouncementWriter and
// registered via the unexported serveAnnouncements), so the real fan-out is not
// reachable from this package. This proxy therefore characterizes the SCALING
// SHAPE of hold time with subscriber count (each subscriber ≈ one non-blocking
// send under the lock), not an absolute production number.
func electAndInstallFanout(s *Server, h *relayHandler, subs []chan struct{}) {
	s.routeMu.Lock()
	defer s.routeMu.Unlock()
	if !electAndInstallLocked(s, h) {
		return
	}
	for _, ch := range subs {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

// BenchmarkRouteInstall_Fanout measures how the routeMu critical-section hold
// time scales with peer announcement fan-out. Sub-runs at N = 0, 8, 64
// subscribers. Each subscriber channel is buffered to b.N+1 (never fills), so
// every send succeeds — modeling the common case where peer subscribers keep
// up. PROXY: see electAndInstallFanout — real AnnouncementWriters cannot be
// attached from this package, so N is a subscriber count stand-in via synthetic
// sends. Read the SLOPE across N (marginal hold cost per subscriber), not
// absolute numbers.
func BenchmarkRouteInstall_Fanout(b *testing.B) {
	for _, n := range []int{0, 8, 64} {
		b.Run(fmt.Sprintf("subscribers=%d", n), func(b *testing.B) {
			s := newRecoveryServer()
			subs := make([]chan struct{}, n)
			for i := range subs {
				subs[i] = make(chan struct{}, b.N+1) // never fills → send always succeeds
			}
			hs := make([]*relayHandler, b.N)
			for i := range hs {
				hs[i] = newBenchHandler(moqt.BroadcastPath(fmt.Sprintf("/fan/%d", i)))
			}

			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				electAndInstallFanout(s, hs[i], subs)
			}
		})
	}
}

// BenchmarkRouteDisplacement_Parallel measures routeMu saturation under
// displacement churn — the publisher-mobility path BenchmarkRouteElection_Parallel
// does NOT cover. Each op installs into an OCCUPIED path (bypassing the election
// decision, which is not the routeMu cost under study), so TrackMux.Announce
// displaces the incumbent and its end() spawns an async promoteAlternate that
// also acquires routeMu. Read the saturation (ops/sec) and the -mutexprofile
// against BenchmarkRouteElection_Parallel (empty-slot, no promote): the delta
// is the displacement+promote pressure. Drain is intentionally excluded (its
// time.AfterFunc would create timer-heap churn unrelated to routeMu). ns/op is
// alloc-bound (fresh Announcement per op) — compare saturation, not absolutes.
//
//	Run: go test -run=^$ -bench='RouteElection_Parallel|RouteDisplacement_Parallel' \
//	         -benchtime=2s -cpu=16 -count=5
//
// Finding (2026-07, 16-core): vs the empty-slot bench, displacement churn costs
// ~20% throughput (~384k → ~308k installs/s). The -mutexprofile attributes
// ~65% of routeMu contention to promoteAlternate goroutines (the async promotes
// spawned by each displacement) and ~35% to the install goroutines themselves.
// So the "displacement acquires routeMu >1× per install" concern is real and
// quantified — but the ~308k installs/s ceiling is still ~10²–10⁴× above any
// realistic rate, so the conclusion (routeMu not a demonstrated bottleneck) is
// unchanged; the evidence is now complete for both the empty-slot and
// displacement paths.
func BenchmarkRouteDisplacement_Parallel(b *testing.B) {
	s := newRecoveryServer()
	const paths = 4096
	for i := range paths { // pre-install incumbents so every timed op displaces
		s.routeMu.Lock()
		s.installRoute(newBenchHandler(moqt.BroadcastPath(fmt.Sprintf("/disp/%d", i))))
		s.routeMu.Unlock()
	}
	var counter atomic.Uint64

	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			i := counter.Add(1) % paths
			h := newBenchHandler(moqt.BroadcastPath(fmt.Sprintf("/disp/%d", i)))
			s.routeMu.Lock()
			s.installRoute(h) // displaces incumbent → end() → go promoteAlternate (routeMu)
			s.routeMu.Unlock()
		}
	})
}

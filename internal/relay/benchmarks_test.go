package relay

import (
	"fmt"
	"sync"
	"testing"

	"github.com/qumo-dev/gomoqt/moqt"
)

// ============================================================================
// Frame Pool Benchmarks
// ============================================================================

func BenchmarkFramePool_GetPut(b *testing.B) {
	pool := NewFramePool(DefaultNewFrameCapacity)

	b.ResetTimer()
	b.ReportAllocs()
	for range b.N {
		frame := pool.Get()
		frame.Write([]byte("test"))
		pool.Put(frame)
	}
}

func BenchmarkFramePool_GetPut_Parallel(b *testing.B) {
	pool := NewFramePool(DefaultNewFrameCapacity)

	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			frame := pool.Get()
			frame.Write([]byte("test"))
			pool.Put(frame)
		}
	})
}

func BenchmarkFramePool_LargeFrame(b *testing.B) {
	pool := NewFramePool(10 * 1024 * 1024) // 10MB frames
	payload := make([]byte, 1024*1024)

	b.ResetTimer()
	for range b.N {
		frame := pool.Get()
		frame.Write(payload)
		pool.Put(frame)
	}
}

// ============================================================================
// Group Cache Benchmarks
// ============================================================================

// appendBenchFrames is how many frames an append benchmark lets a cache hold
// before emptying it: enough to link several blocks, few enough to bound memory
// at high b.N (append itself is unbounded).
const appendBenchFrames = 16 * frameBlockSize

// emptyWhenFull returns gc's frames to pool and empties it once it holds
// appendBenchFrames frames, as releaseCache does for an evicted group, so
// append benchmarks reuse pooled frames as production does. Single writer
// only: two concurrent callers could Put the same frame twice.
func emptyWhenFull(gc *groupCache, pool *FramePool) {
	n := int(gc.count.Load())
	if n < appendBenchFrames {
		return
	}
	for b := &gc.head; b != nil && n > 0; b = b.next.Load() {
		for i := range min(n, frameBlockSize) {
			if f := b.slots[i].Load(); f != nil {
				pool.Put(f)
			}
		}
		n -= frameBlockSize
	}
	gc.resetForReuse()
}

// BenchmarkGroupCache_ReadFanOut measures N concurrent readers draining a
// pre-filled cache — the production read hot path (many subscribers per group).
// No writer, so no at-limit artifact; isolates how read cost scales with fan-out,
// which is the regime a relay is designed for. This is the benchmark that
// reflects real groupCache behavior.
func BenchmarkGroupCache_ReadFanOut(b *testing.B) {
	frame := moqt.NewFrame(DefaultNewFrameCapacity)
	frame.Write([]byte("fanout"))
	for _, readers := range []int{1, 10, 50, 100, 200, 500} {
		b.Run(fmt.Sprintf("%dr", readers), func(b *testing.B) {
			gc := newGroupCache(1)
			pool := NewFramePool(DefaultNewFrameCapacity)
			for range 120 {
				gc.append(frame, pool)
			}
			b.ResetTimer()
			b.ReportAllocs()
			var wg sync.WaitGroup
			wg.Add(readers)
			for range readers {
				go func() {
					defer wg.Done()
					for i := 0; i < b.N; i++ {
						_ = gc.next(i % 120)
					}
				}()
			}
			wg.Wait()
		})
	}
}

// ============================================================================
// Group Ring Benchmarks
// ============================================================================

func BenchmarkGroupRing_Reserve(b *testing.B) {
	ring := newGroupRing(DefaultGroupCacheSize, DefaultFramePool)

	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		cache := ring.reserve(moqt.GroupSequence(i))
		ring.decrRef(cache)
	}
}

// ============================================================================
// Group Ring Fill Benchmark
// ============================================================================

func BenchmarkGroupRing_Fill_VariableSize(b *testing.B) {
	tests := []struct {
		name       string
		frameCount int
		frameSize  int
	}{
		{"small_10frames_1KB", 10, 1024},
		{"medium_50frames_2KB", 50, 2048},
		{"large_100frames_10KB", 100, 10240},
	}

	for _, tt := range tests {
		b.Run(tt.name, func(b *testing.B) {
			pool := NewFramePool(DefaultNewFrameCapacity)
			ring := newGroupRing(DefaultGroupCacheSize, pool)

			frame := moqt.NewFrame(tt.frameSize)
			frame.Write(make([]byte, tt.frameSize))

			b.ResetTimer()
			b.ReportAllocs()

			for i := 0; i < b.N; i++ {
				cache := ring.reserve(moqt.GroupSequence(i))
				for j := 0; j < tt.frameCount; j++ {
					cache.append(frame, pool)
				}
				ring.decrRef(cache)
			}
		})
	}
}

// ============================================================================
// Broadcast Operation Benchmarks
// ============================================================================

// BenchmarkBroadcastNotify_Listen measures the cost of a single listen() — the
// read-side primitive every egress goroutine calls on each wakeup (and that the
// deliverGroup seq-guard adds one extra call of per trickle wakeup). It is a
// pure atomic.Pointer load returning a notifyState value, so this is the floor
// cost of participating in the broadcast. A regression here scales directly
// into fan-out: it is paid by every subscriber, every wakeup.
func BenchmarkBroadcastNotify_Listen(b *testing.B) {
	var n broadcastNotify
	n.init()
	b.ResetTimer()
	b.ReportAllocs()
	for range b.N {
		_ = n.listen()
	}
}

// BenchmarkBroadcastNotify_Listen_Parallel measures listen() under the relay's
// actual access pattern: many readers (one egress goroutine per subscriber)
// reading concurrently with a single writer calling notify(). The writer's
// Store invalidates the cache line the readers Load, modeling the real fan-out
// cost; a regression here flags growing read-side contention. The notifier runs
// hot, so its allocations (a channel + state per notify) appear in the harness
// but not in the measured ns/op, which is the reader-side load only.
func BenchmarkBroadcastNotify_Listen_Parallel(b *testing.B) {
	var n broadcastNotify
	n.init()

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
				n.notify()
			}
		}
	})

	b.ResetTimer()
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			s := n.listen()
			_ = s.seq
		}
	})

	b.StopTimer()
	close(stop)
	wg.Wait()
}

// BenchmarkBroadcastNotify_Notify measures the write-side primitive — the cost
// of one broadcast: an atomic seq bump plus a close-and-recreate channel swap
// under the serialize mutex. This is what every delivered group pays (once per
// group, single-writer) and it allocates a fresh channel + notifyState each
// call — allocations inherent to the wake-all design, so this bench guards both
// the cost and the alloc count.
func BenchmarkBroadcastNotify_Notify(b *testing.B) {
	var n broadcastNotify
	n.init()
	b.ResetTimer()
	b.ReportAllocs()
	for range b.N {
		n.notify()
	}
}

// ============================================================================
// Memory Allocation Tracking Benchmarks
// ============================================================================

func BenchmarkMemAllocs_GroupCache_Append(b *testing.B) {
	pool := NewFramePool(DefaultNewFrameCapacity)
	gc := newGroupCache(1)

	frame := moqt.NewFrame(DefaultNewFrameCapacity)
	frame.Write([]byte("test"))

	b.ResetTimer()
	b.ReportAllocs()

	for range b.N {
		gc.append(frame, pool)
		emptyWhenFull(gc, pool)
	}
}

// ============================================================================
// Contention / Lock Pressure Benchmarks
// ============================================================================

// BenchmarkLockPressure_GroupCache runs one appender against N concurrent
// readers of the same group: the relay's model of one ingest filler per group
// fanned out to its subscribers.
func BenchmarkLockPressure_GroupCache(b *testing.B) {
	tests := []struct {
		name    string
		readers int
	}{
		{"1w_1r", 1},
		{"1w_10r", 10},
		{"1w_100r", 100},
	}

	for _, tt := range tests {
		b.Run(tt.name, func(b *testing.B) {
			pool := NewFramePool(DefaultNewFrameCapacity)
			gc := newGroupCache(1)

			frame := moqt.NewFrame(DefaultNewFrameCapacity)
			frame.Write([]byte("test"))

			b.ResetTimer()
			b.ReportAllocs()

			var wg sync.WaitGroup

			wg.Go(func() {
				for range b.N {
					gc.append(frame, pool)
					emptyWhenFull(gc, pool)
				}
			})

			// Readers: work scales with b.N, divided across readers.
			for r := 0; r < tt.readers; r++ {
				wg.Go(func() {
					for i := 0; i < b.N/tt.readers; i++ {
						_ = gc.next(i % 10)
					}
				})
			}

			wg.Wait()
		})
	}
}

// ============================================================================
// Ring Contention Benchmarks
// ============================================================================

func BenchmarkGroupRing_ConcurrentReserveAndGet(b *testing.B) {
	tests := []struct {
		name    string
		writers int
		readers int
	}{
		{"1w_1r", 1, 1},
		{"1w_10r", 1, 10},
		{"10w_10r", 10, 10},
	}

	for _, tt := range tests {
		b.Run(tt.name, func(b *testing.B) {
			ring := newGroupRing(DefaultGroupCacheSize, DefaultFramePool)

			b.ResetTimer()
			b.ReportAllocs()

			var wg sync.WaitGroup

			// Writers
			for w := 0; w < tt.writers; w++ {
				wg.Add(1)
				go func(id int) {
					defer wg.Done()
					for i := 0; i < b.N/tt.writers; i++ {
						cache := ring.reserve(moqt.GroupSequence(i + id*1000000))
						ring.decrRef(cache)
					}
				}(w)
			}

			// Readers
			for range tt.readers {
				wg.Go(func() {
					for range b.N / tt.readers {
						// Pick up the newest group, as a subscriber does.
						if cache := ring.get(ring.head()); cache != nil {
							ring.decrRef(cache)
						}
					}
				})
			}

			wg.Wait()
		})
	}
}

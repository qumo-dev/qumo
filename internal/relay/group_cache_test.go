package relay

import (
	"fmt"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/qumo-dev/gomoqt/moqt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ============================================================================
// groupCache tests
// ============================================================================

// collectFrames returns all frames currently in the group, read through next;
// a reserved-but-not-yet-stored slot reads back as nil.
func collectFrames(gc *groupCache) []*moqt.Frame {
	n := int(gc.count.Load())
	out := make([]*moqt.Frame, n)
	for i := range n {
		out[i] = gc.next(i)
	}
	return out
}

// append stores a copy: the caller may reuse its frame at once.
func TestGroupCache_Append_ClonesData(t *testing.T) {
	gc := newGroupCache(1)
	original := moqt.NewFrame(100)
	original.Write([]byte("original"))

	gc.append(original, DefaultFramePool)
	original.Reset()
	original.Write([]byte("modified"))

	require.Len(t, collectFrames(gc), 1)
	assert.Equal(t, "original", string(collectFrames(gc)[0].Body()))
}

func TestGroupCache_Next(t *testing.T) {
	gc := newGroupCache(1)
	for range 3 {
		frame := moqt.NewFrame(100)
		gc.append(frame, DefaultFramePool)
	}

	tests := map[string]struct {
		idx     int
		wantNil bool
	}{
		"index 0":       {idx: 0, wantNil: false},
		"index 1":       {idx: 1, wantNil: false},
		"index 2":       {idx: 2, wantNil: false},
		"negative":      {idx: -1, wantNil: true},
		"out of bounds": {idx: 3, wantNil: true},
		"large":         {idx: 100, wantNil: true},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			got := gc.next(tt.idx)
			if tt.wantNil {
				assert.Nil(t, got)
			} else {
				assert.NotNil(t, got)
			}
		})
	}
}

func TestGroupCache_ConcurrentAppend(t *testing.T) {
	gc := newGroupCache(1)

	const goroutines = 10
	const appendsPerGoroutine = 20 // Stay under MaxFramesPerGroup (256)

	var wg sync.WaitGroup
	for range goroutines {
		wg.Go(func() {
			for range appendsPerGoroutine {
				frame := moqt.NewFrame(100)
				frame.Write([]byte("data"))
				gc.append(frame, DefaultFramePool)
			}
		})
	}
	wg.Wait()

	assert.Len(t, collectFrames(gc), goroutines*appendsPerGoroutine)
}

// ============================================================================
// groupRing tests
// ============================================================================

func TestGroupRing_EarliestAvailable(t *testing.T) {
	ring := newGroupRing(DefaultGroupCacheSize, DefaultFramePool)
	size := ringPosition(ring.size)

	tests := map[string]struct {
		head     ringPosition
		expected ringPosition
	}{
		"zero":            {head: 0, expected: 1},
		"one":             {head: 1, expected: 1},
		"five":            {head: 5, expected: 1},
		"exactly at size": {head: size, expected: 1},
		"one past size":   {head: size + 1, expected: 2},
		"five past size":  {head: size + 5, expected: 6},
		"large value":     {head: 100, expected: 100 - size + 1},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			ring.pos.Store(uint64(tt.head))
			assert.Equal(t, tt.expected, ring.earliestAvailable(), "head=%d", tt.head)
		})
	}
}

// A publisher numbers its groups as it likes: a track joined late starts past
// 1, and one that dropped groups has gaps. The ring hands groups out by the
// order they arrived in, each keeping its own sequence.
func TestGroupRing_Get_SequencesNotStartingAtOneOrDense(t *testing.T) {
	tests := map[string][]moqt.GroupSequence{
		"starting past one": {3, 4, 5},
		"with gaps":         {1, 5, 9},
		"a single late one": {7},
		"wrapping the ring": {10, 20, 30, 40, 50, 60},
		"out of order":      {5, 4, 6},
	}
	for name, seqs := range tests {
		t.Run(name, func(t *testing.T) {
			const size = 4
			ring := newGroupRing(size, DefaultFramePool)

			for _, seq := range seqs {
				ring.reserve(seq)
			}

			require.Equal(t, ringPosition(len(seqs)), ring.head())
			for pos := ring.earliestAvailable(); pos <= ring.head(); pos++ {
				got := ring.get(pos)
				require.NotNil(t, got, "position %d", pos)
				assert.Equal(t, seqs[pos-1], got.seq, "position %d", pos)
				ring.decrRef(got)
			}
		})
	}
}

func TestGroupRing_Get_BeforeAnyReserve(t *testing.T) {
	ring := newGroupRing(DefaultGroupCacheSize, DefaultFramePool)

	assert.Nil(t, ring.get(1))
}

// ============================================================================
// groupRing.reserve tests
// ============================================================================

func TestGroupRing_Reserve_StampsArrival(t *testing.T) {
	ring := newGroupRing(DefaultGroupCacheSize, DefaultFramePool)

	before := monoNanos()
	first := ring.reserve(moqt.GroupSequence(1))
	second := ring.reserve(moqt.GroupSequence(2))
	after := monoNanos()

	a1, a2 := first.ingressArrivalNano.Load(), second.ingressArrivalNano.Load()
	assert.GreaterOrEqual(t, a1, before)
	assert.GreaterOrEqual(t, a2, a1, "groups are stamped in arrival order")
	assert.LessOrEqual(t, a2, after)
}

func TestGroupRing_Reserve_AdvancesHead(t *testing.T) {
	ring := newGroupRing(DefaultGroupCacheSize, DefaultFramePool)
	require.Equal(t, ringPosition(0), ring.head(), "no group reserved yet")

	for i := range 5 {
		ring.reserve(moqt.GroupSequence(i + 1))
	}

	assert.Equal(t, ringPosition(5), ring.head())
}

func TestGroupRing_Reserve_SlotVisibleBeforeFill(t *testing.T) {
	ring := newGroupRing(DefaultGroupCacheSize, DefaultFramePool)

	// reserve stores the cache at its position before any frame is read.
	cache := ring.reserve(moqt.GroupSequence(1))

	got := ring.get(ringPosition(1))
	require.NotNil(t, got)
	assert.Same(t, cache, got)
	assert.False(t, cache.isComplete(), "should not be complete before fill")
}

func TestGroupRing_Reserve_WrapAround(t *testing.T) {
	ring := newGroupRing(4, DefaultFramePool)

	for i := range 8 {
		ring.reserve(moqt.GroupSequence(i + 1))
	}

	assert.Equal(t, ringPosition(8), ring.head())
	// seq=5 overwrote seq=1 at the same slot (mod 4).
	got := ring.get(ringPosition(5))
	require.NotNil(t, got)
	assert.Equal(t, moqt.GroupSequence(5), got.seq)
	assert.Nil(t, ring.get(ringPosition(1)), "the overwritten group is gone")
}

// ============================================================================
// groupRing.fill tests
// ============================================================================

// fill stores a copy of each frame in order, then marks the group complete.
func TestGroupRing_Fill_FramesStored(t *testing.T) {
	ring := newGroupRing(DefaultGroupCacheSize, DefaultFramePool)
	cache := ring.reserve(moqt.GroupSequence(1))
	src := &fakeFrameSource{
		frames: [][]byte{[]byte("frame-0"), []byte("frame-1"), []byte("frame-2")},
	}
	require.False(t, cache.isComplete())

	ring.fill(src, cache, nil)

	require.True(t, cache.isComplete())
	for i := range 3 {
		require.NotNil(t, cache.next(i), "frame %d", i)
		assert.Equal(t, fmt.Sprintf("frame-%d", i), string(cache.next(i).Body()), "frame %d", i)
	}
	assert.Nil(t, cache.next(3), "no frame beyond index 2")
}

// fill calls onFrame with each frame's length, then with 0 once complete.
func TestGroupRing_Fill_OnFrame(t *testing.T) {
	tests := map[string]struct {
		frames [][]byte
		want   []int
	}{
		"zero frames": {frames: nil, want: []int{0}},
		"one frame":   {frames: [][]byte{[]byte("data")}, want: []int{4, 0}},
		"two frames":  {frames: [][]byte{[]byte("ab"), []byte("cde")}, want: []int{2, 3, 0}},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			ring := newGroupRing(DefaultGroupCacheSize, DefaultFramePool)
			cache := ring.reserve(moqt.GroupSequence(1))
			var got []int

			ring.fill(&fakeFrameSource{frames: tt.frames}, cache, func(n int) { got = append(got, n) })

			assert.Equal(t, tt.want, got)
		})
	}
}

// ============================================================================
// groupRing.fill concurrent tests
// ============================================================================

func TestGroupRing_Fill_ConcurrentGroups(t *testing.T) {
	const numGroups = 16
	const framesPerGroup = 8
	ring := newGroupRing(numGroups, DefaultFramePool)

	caches := make([]*groupCache, numGroups)
	for i := range numGroups {
		caches[i] = ring.reserve(moqt.GroupSequence(i + 1))
	}

	var wg sync.WaitGroup
	for i := range numGroups {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			frames := make([][]byte, framesPerGroup)
			for j := range framesPerGroup {
				frames[j] = fmt.Appendf(nil, "g%d-f%d", idx, j)
			}
			ring.fill(&fakeFrameSource{frames: frames}, caches[idx], nil)
		}(i)
	}
	wg.Wait()

	for i, c := range caches {
		assert.True(t, c.isComplete(), "group %d should be complete", i)
		for j := range framesPerGroup {
			require.NotNil(t, c.next(j), "group %d frame %d should exist", i, j)
			assert.Equal(t, fmt.Sprintf("g%d-f%d", i, j), string(c.next(j).Body()))
		}
	}
}

// TestGroupRing_Fill_ConcurrentFasterThanSerial verifies that concurrent fills
// complete in roughly framesPerGroup×delay time, not numGroups×framesPerGroup×delay.
// Uses testing/synctest for deterministic time control.
func TestGroupRing_Fill_ConcurrentFasterThanSerial(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const numGroups = 6
		const framesPerGroup = 3
		const delay = 10 * time.Millisecond

		ring := newGroupRing(numGroups, DefaultFramePool)
		caches := make([]*groupCache, numGroups)
		for i := range numGroups {
			caches[i] = ring.reserve(moqt.GroupSequence(i + 1))
		}

		allDone := make(chan struct{})
		var wg sync.WaitGroup
		for i := range numGroups {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				frames := make([][]byte, framesPerGroup)
				for j := range framesPerGroup {
					frames[j] = []byte("x")
				}
				src := &fakeSlowFrameSource{
					frames: frames,
					delay:  delay,
				}
				ring.fill(src, caches[idx], nil)
			}(i)
		}
		go func() {
			wg.Wait()
			close(allDone)
		}()

		// All goroutines sleep concurrently; advance past framesPerGroup×delay.
		serialTime := time.Duration(numGroups*framesPerGroup) * delay
		concurrentTime := time.Duration(framesPerGroup) * delay

		time.Sleep(concurrentTime + delay)
		synctest.Wait()

		select {
		case <-allDone:
			// good: completed in roughly framesPerGroup×delay
		default:
			t.Fatalf("fills should complete within %v, not the serial %v",
				concurrentTime+delay, serialTime)
		}
	})
}

// ============================================================================
// Benchmarks
// ============================================================================

func BenchmarkGroupCache_Next(b *testing.B) {
	gc := newGroupCache(1)
	for range 100 {
		frame := moqt.NewFrame(1500)
		gc.append(frame, DefaultFramePool)
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = gc.next(i % 100)
	}
}

func BenchmarkGroupRing_Get(b *testing.B) {
	ring := newGroupRing(DefaultGroupCacheSize, DefaultFramePool)
	for i := range ring.size {
		ring.reserve(moqt.GroupSequence(i + 1))
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		cache := ring.get(ringPosition(1 + i%ring.size))
		ring.decrRef(cache)
	}
}

func BenchmarkGroupRing_Ingest(b *testing.B) {
	pool := NewFramePool(DefaultNewFrameCapacity)
	ring := newGroupRing(DefaultGroupCacheSize, pool)

	frame := moqt.NewFrame(DefaultNewFrameCapacity)
	frame.Write(make([]byte, 1000))

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		cache := ring.reserve(moqt.GroupSequence(i))
		for range 10 {
			cache.append(frame, pool)
		}
		ring.decrRef(cache)
	}
}

func TestGroupRing_Stress(t *testing.T) {
	const numReaders = 10
	const numGroups = 1000
	const ringSize = 8

	pool := NewFramePool(DefaultNewFrameCapacity)
	ring := newGroupRing(ringSize, pool)

	var wg sync.WaitGroup

	// Start readers
	for r := range numReaders {
		wg.Add(1)
		go func(readerID int) {
			defer wg.Done()
			for g := 1; g < numGroups; g++ {
				// Sleep to simulate processing lag
				time.Sleep(time.Duration(g%3) * time.Microsecond)

				cache := ring.get(ringPosition(g))
				if cache != nil {
					// Read frame
					_ = cache.next(0)
					ring.decrRef(cache)
				}
			}
		}(r)
	}

	// Start writer (ingest)
	wg.Go(func() {
		for g := 1; g < numGroups; g++ {
			cache := ring.reserve(moqt.GroupSequence(g))

			// Simulate concurrent fill
			wg.Add(1)
			go func(c *groupCache, groupSeq int) {
				defer wg.Done()
				time.Sleep(time.Duration(groupSeq%5) * time.Microsecond)

				src := &fakeFrameSource{
					frames: [][]byte{[]byte("frame-data")},
				}
				ring.fill(src, c, nil)
			}(cache, g)
		}
	})

	wg.Wait()
}

func TestGroupRing_Reserve_HighestSeq(t *testing.T) {
	tests := map[string]struct {
		reserved []moqt.GroupSequence
		want     []moqt.GroupSequence // highestSeq of each reserved cache
	}{
		"in order":     {reserved: []moqt.GroupSequence{1, 2, 3}, want: []moqt.GroupSequence{1, 2, 3}},
		"out of order": {reserved: []moqt.GroupSequence{3, 7, 5}, want: []moqt.GroupSequence{3, 7, 7}},
		// A later, lower group does not lower the bound, and a group that
		// arrives afterwards does not raise an earlier group's bound.
		"kept after eviction": {reserved: []moqt.GroupSequence{9, 1, 2, 10}, want: []moqt.GroupSequence{9, 9, 9, 10}},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			ring := newGroupRing(2, DefaultFramePool)
			got := make([]moqt.GroupSequence, 0, len(tt.reserved))
			for _, seq := range tt.reserved {
				got = append(got, ring.reserve(seq).highestSeq)
			}

			assert.Equal(t, tt.want, got)
		})
	}
}

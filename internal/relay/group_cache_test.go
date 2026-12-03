package relay

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"runtime"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/qumo-dev/gomoqt/moqt"
	"github.com/qumo-dev/gomoqt/transport"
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

// A frame's timestamp is kept as it arrived: the clone copies more than the
// body WriteTo writes.
func TestGroupCache_Append_KeepsTimestamp(t *testing.T) {
	gc := newGroupCache(1)
	f := moqt.NewFrame(4)
	f.Timestamp = 33

	gc.append(f, NewFramePool(64))

	got := collectFrames(gc)
	require.Len(t, got, 1)
	assert.Equal(t, uint64(33), got[0].Timestamp)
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
	const appendsPerGoroutine = 200 // spans several blocks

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

// A group's last frame is yielded even when it is appended, and the group marked
// complete, while a reader is between its two reads. No seam opens that window
// on demand, so the test runs the race until it would have been hit many times:
// with the reads in the other order, it lost about 1 frame in 20,000 groups.
func TestGroupCache_Frames_LastFrameBesideCompletion(t *testing.T) {
	const groups = 400_000

	frame := moqt.NewFrame(8)
	_, err := frame.Write([]byte{1})
	require.NoError(t, err)

	lost := 0
	for range groups {
		gc := newGroupCache(1)
		filled := make(chan struct{})
		go func() {
			defer close(filled)
			gc.append(frame, DefaultFramePool)
			gc.markComplete()
		}()

		got := 0
		for range gc.frames(func() bool { runtime.Gosched(); return true }) {
			got++
		}
		<-filled
		if got != 1 {
			lost++
		}
	}

	assert.Zero(t, lost, "groups whose last frame was not yielded")
}

// frames yields every frame of a group in order however many blocks it takes,
// while the group is still being filled and after.
func TestGroupCache_Frames_AcrossBlocks(t *testing.T) {
	for _, n := range []int{0, 1, frameBlockSize - 1, frameBlockSize, frameBlockSize + 1, 3*frameBlockSize + 7} {
		t.Run(fmt.Sprintf("%d frames", n), func(t *testing.T) {
			gc := newGroupCache(1)
			appended := 0
			// wait plays the filler: one frame per call, then the group's end.
			wait := func() bool {
				if appended == n {
					gc.markComplete()
					return true
				}
				f := moqt.NewFrame(4)
				_, err := f.Write(binary.BigEndian.AppendUint32(nil, uint32(appended)))
				require.NoError(t, err)
				gc.append(f, DefaultFramePool)
				appended++
				return true
			}

			assertFrameOrder(t, gc, wait, n)
			assertFrameOrder(t, gc, func() bool { return false }, n)
			assert.Nil(t, gc.next(n))
		})
	}
}

// assertFrameOrder reads gc and checks it yields n frames numbered from 0.
func assertFrameOrder(tb testing.TB, gc *groupCache, wait func() bool, n int) {
	tb.Helper()
	i := 0
	for f := range gc.frames(wait) {
		assert.Equal(tb, uint32(i), binary.BigEndian.Uint32(f.Body()))
		i++
	}
	assert.Equal(tb, n, i)
}

func TestGroupRing_Reserve_ReusesGroupOfManyBlocks(t *testing.T) {
	pool := NewFramePool(8)
	ring := newGroupRing(1, pool)
	long := ring.reserve(1)
	ring.fill(&fakeFrameSource{frames: make([][]byte, 2*frameBlockSize+1)}, long, nil)

	ring.releaseCache(long)
	long.released.Store(false)

	assert.Empty(t, collectFrames(long))
	assert.Nil(t, long.next(frameBlockSize))
}

func TestGroupRing_Fill_Limit(t *testing.T) {
	const capacity = 100
	tests := map[string]struct {
		limit      int64
		frames     [][]byte
		wantFrames int
		wantAbort  bool
	}{
		"at the limit": {
			limit: 2 * (capacity + frameOverhead), frames: make([][]byte, 2), wantFrames: 2,
		},
		"one frame past the limit": {
			limit: 2 * (capacity + frameOverhead), frames: make([][]byte, 3), wantFrames: 2, wantAbort: true,
		},
		"a large frame is charged its size": {
			limit: 1000, frames: [][]byte{make([]byte, 2000)}, wantFrames: 0, wantAbort: true,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			ring := newGroupRing(DefaultGroupCacheSize, NewFramePool(capacity))
			ring.maxGroupBytes = tt.limit
			src := &fakeFrameSource{frames: tt.frames}
			cache := ring.reserve(1)

			ring.fill(src, cache, nil)

			assert.Len(t, collectFrames(cache), tt.wantFrames)
			assert.True(t, cache.isComplete(), "readers must not wait for more")
			assert.Equal(t, tt.wantAbort, cache.isAborted())
			assert.Equal(t, tt.wantAbort, src.cancelled, "upstream told to stop")
			if tt.wantAbort {
				assert.Equal(t, moqt.GroupTooLargeErrorCode, cache.abortedWith(), "the relay's own limit")
			}
		})
	}
}

// The limit is per group: a group reusing the cache of one that was charged, or
// aborted, starts afresh.
func TestGroupRing_Fill_LimitAfterReuse(t *testing.T) {
	ring := newGroupRing(1, NewFramePool(8))
	ring.maxGroupBytes = 2 * (8 + frameOverhead)

	for seq := range 20 {
		cache := ring.reserve(moqt.GroupSequence(seq + 1))
		over := seq%2 == 0
		n := 2
		if over {
			n = 3
		}
		ring.fill(&fakeFrameSource{frames: make([][]byte, n)}, cache, nil)

		assert.Equal(t, over, cache.isAborted(), "group %d", seq+1)
	}
}

// A group reset upstream is not taken for one that ended, and subscribers get
// upstream's reason for the reset.
func TestGroupRing_Fill_UpstreamReset(t *testing.T) {
	tests := map[string]struct {
		err       error
		wantAbort bool
		wantCode  moqt.GroupErrorCode
	}{
		"clean end": {err: io.EOF},
		"cut off":   {err: io.ErrUnexpectedEOF, wantAbort: true, wantCode: moqt.InternalGroupErrorCode},
		"reset by the publisher": {
			err:       &moqt.GroupError{StreamError: &transport.StreamError{ErrorCode: transport.StreamErrorCode(moqt.EvictedGroupErrorCode), Remote: true}},
			wantAbort: true,
			wantCode:  moqt.EvictedGroupErrorCode,
		},
		"reset by the publisher, wrapped": {
			err:       fmt.Errorf("read: %w", &moqt.GroupError{StreamError: &transport.StreamError{ErrorCode: transport.StreamErrorCode(moqt.ExpiredGroupErrorCode), Remote: true}}),
			wantAbort: true,
			wantCode:  moqt.ExpiredGroupErrorCode,
		},
		"not a group reset": {err: errors.New("session closed"), wantAbort: true, wantCode: moqt.InternalGroupErrorCode},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			ring := newGroupRing(DefaultGroupCacheSize, DefaultFramePool)
			cache := ring.reserve(1)

			ring.fill(&fakeFrameSource{frames: [][]byte{{1}}, err: tt.err}, cache, nil)

			assert.True(t, cache.isComplete())
			assert.Equal(t, tt.wantAbort, cache.isAborted())
			assert.Equal(t, tt.wantCode, cache.abortedWith())
		})
	}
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

package relay

import (
	"errors"
	"io"
	"iter"
	"log/slog"
	"sync"
	"sync/atomic"

	"github.com/qumo-dev/gomoqt/moqt"
)

// frameSource is satisfied by *moqt.GroupReader and can be implemented by
// test fakes to exercise fill without a real MoQT connection.
type frameSource interface {
	// ReadFrame reads the next frame into buf. io.EOF is the clean end of the
	// group; any other error, such as a reset, ends it early.
	ReadFrame(buf *moqt.Frame) error
	// CancelRead tells upstream to stop sending the group.
	CancelRead(code moqt.GroupErrorCode)
}

var _ frameSource = (*moqt.GroupReader)(nil)

// Reasons in metricGroupsAbortedTotal.
const (
	abortLimit    = "limit"
	abortUpstream = "upstream"
)

const DefaultGroupCacheSize = 8

// DefaultMaxGroupBytes bounds the memory one group takes in the cache, and so a
// track's ring to its size times that. It is a ceiling, not an allocation: a
// group takes what its frames take. 64 MiB holds an 8 to 10 s GOP of a 4K
// stream at 40 to 50 Mbit/s, so a legitimate long-GOP stream is not aborted
// for every viewer.
//
// Memory is not bounded per track on top: evicted groups stay while a slow
// subscriber reads them, so such a limit would let a few subscribers that stop
// reading get the track's new groups aborted for everyone.
const DefaultMaxGroupBytes = 64 << 20

// frameOverhead is charged per frame on top of its buffer, so frames with no
// payload are bounded too.
const frameOverhead = 64

// frameBlockSize is the number of frames a block holds: a typical video group
// (60 fps x 2 s) fits in the first.
const frameBlockSize = 256

// frameBlock is a run of frame slots. Blocks are linked rather than
// reallocated, so a slot never moves once a reader can see it.
type frameBlock struct {
	slots [frameBlockSize]atomic.Pointer[moqt.Frame]
	next  atomic.Pointer[frameBlock]
}

type groupCache struct {
	// head is the first block of a lock-free append-only list of per-frame
	// atomic pointers, reused across group generations via the ring's gcPool.
	// append reserves a slot by incrementing count (the published length), then
	// Stores its clone into that slot; readers Load slots. Appends and reads
	// take no lock, and a block is allocated only every frameBlockSize frames.
	//
	// Concurrency: appends are concurrency-safe (the add to count reserves a
	// unique slot per appender, so no frame is lost or overwritten) and
	// data-race-free (count and each slot are accessed only through atomics, and
	// distinct slots are distinct memory locations). In production, append is
	// single-writer per cache (one fill goroutine), so slots fill in order.
	head frameBlock
	// count is the number of reserved slots: the append reservation counter (each
	// append increments it to claim a unique slot) and the number of slots
	// snapshot/releaseCache scan. It is NOT on the read path — readers (next)
	// detect availability from the slot itself, since an unstored or beyond-count
	// slot is nil (slots[i] != nil implies i < count: slots go non-nil only after
	// append advances count past them, and count only drops in resetForReuse,
	// which nils the slots in the same pass). So a reserved-but-not-yet-Stored
	// slot reads back nil and the egress loop waits for the next broadcast.
	count atomic.Int32

	// seq is the group's sequence as its publisher numbered it, and pos its
	// place in the ring: the count of groups reserved up to and including it.
	// The two differ whenever the publisher's first group is not 1 or its
	// sequences have gaps, so the ring is addressed by pos alone.
	seq      moqt.GroupSequence
	pos      ringPosition
	complete atomic.Bool // True when no more frames will be added
	aborted  atomic.Bool // True when the group ended early; set before complete
	// abortCode is what a subscriber's stream of an aborted group is reset
	// with: upstream's code, or GroupTooLarge for the relay's own limit. Set before
	// aborted.
	abortCode atomic.Uint32
	refCount  atomic.Int32
	evicted   atomic.Bool
	released  atomic.Bool

	// bytes is what the group is charged against maxGroupBytes. Only the
	// filler uses it.
	bytes int64

	// highestSeq is the highest sequence among this group and every group
	// reserved before it. Groups arrive out of sequence order, so egress uses
	// it after a skip to bound the groups the subscriber may have missed
	// without counting groups that arrived after this one.
	highestSeq moqt.GroupSequence

	// ingressArrivalNano is the instant the group was reserved into the ring, on
	// monoNanos's clock. reserve stamps it in every build before the cache is
	// published; egress expiry measures a group's age from it (group_expiry.go),
	// and the instrument build its ring residence. Atomic because the fill
	// worker and egress goroutines access the cache concurrently.
	ingressArrivalNano atomic.Int64

	// Mechanism-investigation stamps (instrument build only; see
	// stage_latency.go). firstBroadcastNano is on monoNanos's clock (it is
	// measured against ingressArrivalNano), the others UnixNano. All atomic
	// (fill worker + N egress goroutines touch them concurrently), zeroed in
	// clearArrival on reserve.
	//   firstBroadcastNano: when fill first broadcast this generation's data
	//     (reserve→here = fill/ingest latency; here→pickup = egress wake latency).
	//   firstPickupNano:    first egress goroutine to enter deliverGroup for this
	//     generation (drives the concurrent-active-groups gauge).
	//   lastEndNano:        latest deliverGroup end across the fleet (group span).
	//nolint:unused // instrument-build only
	firstBroadcastNano atomic.Int64
	//nolint:unused // instrument-build only
	firstPickupNano atomic.Int64
	//nolint:unused // instrument-build only
	lastEndNano atomic.Int64
}

func newGroupCache(seq moqt.GroupSequence) *groupCache {
	return &groupCache{seq: seq}
}

// slot returns the slot of frame n, linking the blocks up to it.
func (gc *groupCache) slot(n int) *atomic.Pointer[moqt.Frame] {
	b := &gc.head
	for ; n >= frameBlockSize; n -= frameBlockSize {
		next := b.next.Load()
		if next == nil {
			next = new(frameBlock)
			if !b.next.CompareAndSwap(nil, next) {
				next = b.next.Load() // another appender linked it first
			}
		}
		b = next
	}
	return &b.slots[n]
}

// resetForReuse clears the slots and count so the cache can be reused for a new
// group generation. Called only on a cache that no reader can observe (during
// ring.reserve init and releaseCache). It keeps the first block and drops the
// others.
func (gc *groupCache) resetForReuse() {
	for i := range min(int(gc.count.Load()), frameBlockSize) {
		gc.head.slots[i].Store(nil)
	}
	gc.head.next.Store(nil)
	gc.count.Store(0)
}

// isComplete returns true if the group has finished receiving all frames.
func (gc *groupCache) isComplete() bool {
	return gc.complete.Load()
}

// markComplete marks the group as complete.
func (gc *groupCache) markComplete() {
	gc.complete.Store(true)
}

// abort marks the group as ended early: no more frames follow, and those held
// are not the whole group. Subscribers' streams of it are reset with code.
func (gc *groupCache) abort(code moqt.GroupErrorCode) {
	gc.abortCode.Store(uint32(code))
	gc.aborted.Store(true)
	gc.complete.Store(true)
}

// isAborted returns true if the group ended early.
func (gc *groupCache) isAborted() bool {
	return gc.aborted.Load()
}

// abortedWith returns the code an aborted group's streams are reset with.
func (gc *groupCache) abortedWith() moqt.GroupErrorCode {
	return moqt.GroupErrorCode(gc.abortCode.Load())
}

func (gc *groupCache) incrRef() {
	gc.refCount.Add(1)
}

// append clones f into the cache using pool. It is thread-safe and safe to call
// concurrently: each appender reserves a unique slot by incrementing count, so
// concurrent appends never lose or overwrite a frame. count and the reserved
// slot are accessed only through atomics, so concurrent readers are
// data-race-free.
func (gc *groupCache) append(f *moqt.Frame, pool *FramePool) {
	clone := pool.Get()
	_, _ = f.WriteTo(clone)
	// WriteTo copies the body alone.
	clone.Timestamp = f.Timestamp

	// A concurrent reader may see count past a slot before the Store below; it
	// reads that slot as nil (not ready) and waits.
	n := int(gc.count.Add(1)) - 1
	gc.slot(n).Store(clone)
}

// next returns the frame at index, or nil if the index is out of range or its
// slot has not been stored yet — unfilled and beyond-count slots are both nil, so
// a reader detects "not available" from the slot itself without consulting count.
// Lock-free: slots are only ever published through atomics, so this is
// data-race-free under the Go memory model. It walks the blocks before index;
// frames reads a group in order without walking again.
func (gc *groupCache) next(index int) *moqt.Frame {
	if index < 0 {
		return nil
	}
	b := &gc.head
	for ; index >= frameBlockSize; index -= frameBlockSize {
		if b = b.next.Load(); b == nil {
			return nil
		}
	}
	return b.slots[index].Load()
}

// frames yields the group's frames in order for use with range-over-func. When
// the next frame is not yet available it consults wait: for a still-filling
// (trickle) group wait should block until more frames may be ready and return
// true, or return false to stop iteration (e.g. the subscriber cancelled).
// Iteration also ends once the group is complete. groupCache owns frame ordering
// and completion; the caller owns the wakeup/cancellation policy via wait.
func (gc *groupCache) frames(wait func() bool) iter.Seq[*moqt.Frame] {
	return func(yield func(*moqt.Frame) bool) {
		b, i := &gc.head, 0
		for {
			// Read complete before the slot: the filler appends its last frame
			// before marking the group complete, so a slot that is empty after
			// complete was seen set has no frame. Read the other way round, the
			// last frame could land between the two reads and be lost.
			complete := gc.isComplete()
			if i == frameBlockSize {
				if next := b.next.Load(); next != nil {
					b, i = next, 0
				}
			}
			var frame *moqt.Frame
			if i < frameBlockSize {
				frame = b.slots[i].Load()
			}
			if frame != nil {
				if !yield(frame) {
					return
				}
				i++
				continue
			}
			if complete || !wait() {
				return
			}
		}
	}
}

func newGroupRing(size int, pool *FramePool) *groupRing {
	ring := &groupRing{
		caches: make([]atomic.Pointer[groupCache], size),
		pool:   pool,
		size:   size,

		maxGroupBytes: DefaultMaxGroupBytes,
	}
	ring.gcPool.New = func() any {
		return newGroupCache(0)
	}
	return ring
}

// ringPosition is a group's place in a groupRing: 1 for the first group
// reserved, 2 for the next, in arrival order. It is not the group's sequence.
// Subscribers are served by position, so groups that arrive out of sequence
// order leave in the order they arrived, and a new subscriber starts at the
// group that arrived last.
type ringPosition uint64

type groupRing struct {
	mu     sync.RWMutex
	caches []atomic.Pointer[groupCache]
	pool   *FramePool
	size   int
	pos    atomic.Uint64
	gcPool sync.Pool

	// maxGroupBytes bounds what one group is charged. Set before the first
	// reserve.
	maxGroupBytes int64

	// maxSeq is the highest group sequence reserved so far. Only reserve
	// uses it; readers see it through each cache's highestSeq, which is
	// published with the cache. Atomic only so the multi-writer reserve
	// benchmarks stay race-free.
	maxSeq atomic.Uint64

	// stages is the stage-latency collector shared with the owning distributor
	// (set in newTrackDistributor). Nil-safe no-op in the default build.
	stages *stageCollector
}

// reserve atomically allocates a ring slot for seq and returns the new cache.
// It must be called from the ingest goroutine (single writer) to preserve group ordering.
func (ring *groupRing) reserve(seq moqt.GroupSequence) *groupCache {
	// Prepare the new cache before acquiring the lock — it is private until Swap.
	cache := ring.gcPool.Get().(*groupCache)
	cache.seq = seq
	cache.complete.Store(false)
	cache.aborted.Store(false)
	cache.abortCode.Store(0)
	cache.bytes = 0
	cache.refCount.Store(1) // 1 reference for the in-flight filler
	cache.evicted.Store(false)
	cache.released.Store(false)
	// Reinitialize content state so the read contract does not depend on
	// releaseCache having cleaned up: clear the slots and reset count to 0.
	cache.resetForReuse()

	// Clear the instrument-only stamps of the cache's previous generation
	// (no-op in the default build), then stamp this generation's arrival
	// before the Swap below publishes the cache to egress.
	ring.stages.clearArrival(cache)
	cache.ingressArrivalNano.Store(monoNanos())

	highest := moqt.GroupSequence(ring.maxSeq.Load())
	if seq > highest {
		highest = seq
		ring.maxSeq.Store(uint64(seq)) // single writer in production: no CAS needed
	}
	cache.highestSeq = highest
	pos := ring.pos.Add(1)
	cache.pos = ringPosition(pos)
	idx := int(pos % uint64(ring.size))

	ring.mu.Lock()
	old := ring.caches[idx].Swap(cache)
	if old != nil {
		ring.markEvictedLocked(old)
	}
	ring.mu.Unlock()
	return cache
}

// fill reads all frames from group into cache, calling onFrame after each frame
// and once more when the group is complete.
// onFrame receives the byte length of the frame just appended, or 0 on the
// completion call (after markComplete). It is safe to call fill concurrently
// for different groups.
//
// onFrame is called per frame (not per group) on purpose: it drives both
// per-frame byte accounting AND the subscriber wakeup (broadcast). Egress waits
// for a wakeup at two points — between groups and, for a group whose frames
// trickle in over time, between frames within the group (deliverGroup). The
// per-frame wakeup is what delivers each trickled frame immediately; it is the
// sole delivery mechanism (the egress wait has no poll-timer fallback — see the
// egress wait comment and TestRelayChain_NotifyTimeoutNotLoadBearing), so
// collapsing it to a per-group wakeup would stall intra-group frames. The wakeup
// is cheap: a non-blocking send that mostly hits the buffered channel's default
// branch.
func (ring *groupRing) fill(group frameSource, cache *groupCache, onFrame func(n int)) {
	buf := ring.pool.Get()
	defer ring.pool.Put(buf)
	defer ring.decrRef(cache) // filler completes and releases its reference

	frameCount := 0
	for {
		err := group.ReadFrame(buf)
		if errors.Is(err, io.EOF) {
			cache.markComplete()
			break
		}
		if err != nil {
			slog.Debug("group ended early upstream", "seq", cache.seq, "frames", frameCount, "error", err)
			metricGroupsAbortedTotal.WithLabelValues(abortUpstream).Inc()
			cache.abort(upstreamResetCode(err))
			break
		}
		if !ring.charge(cache, buf) {
			slog.Warn("group exceeded the relay's cache limit; aborting it",
				"seq", cache.seq, "frames", frameCount, "group_bytes", cache.bytes, "max_group_bytes", ring.maxGroupBytes)
			metricGroupsAbortedTotal.WithLabelValues(abortLimit).Inc()
			group.CancelRead(moqt.GroupTooLargeErrorCode)
			cache.abort(moqt.GroupTooLargeErrorCode)
			break
		}
		frameCount++
		n := buf.Len()
		t0 := ring.stages.now()
		cache.append(buf, ring.pool)
		ring.stages.ingressFrame(t0)
		// Stamp the first-broadcast instant (splits ring residence into fill vs
		// egress-wake latency); onFrame triggers the broadcast right after.
		ring.stages.groupBroadcast(cache)
		if onFrame != nil {
			onFrame(n)
		}
	}
	slog.Debug("group cached", "seq", cache.seq, "frames", frameCount)
	if onFrame != nil {
		onFrame(0) // signals group completion; no new bytes
	}
}

// upstreamResetCode returns the code upstream reset a group with, so
// subscribers get the publisher's reason. A group cut off another way, such as
// by its session ending, is Internal.
func upstreamResetCode(err error) moqt.GroupErrorCode {
	if ge, ok := errors.AsType[*moqt.GroupError](err); ok {
		return ge.GroupErrorCode()
	}
	return moqt.InternalGroupErrorCode
}

// charge counts f against the limit of cache's group. It returns false when f
// would put the group past it. A frame is charged at least the pool's buffer,
// which is what holds it.
func (ring *groupRing) charge(cache *groupCache, f *moqt.Frame) bool {
	n := int64(max(f.Len(), ring.pool.Capacity)) + frameOverhead
	if cache.bytes+n > ring.maxGroupBytes {
		return false
	}
	cache.bytes += n
	return true
}

// get returns the group reserved at pos with a reference held, or nil when the
// ring no longer holds it.
func (ring *groupRing) get(pos ringPosition) *groupCache {
	ring.mu.RLock()
	defer ring.mu.RUnlock()

	idx := uint64(pos) % uint64(ring.size)
	cache := ring.caches[idx].Load()
	if cache != nil && cache.pos == pos && !cache.released.Load() {
		cache.incrRef()
		return cache
	}
	return nil
}

func (ring *groupRing) decrRef(gc *groupCache) {
	if gc.refCount.Add(-1) == 0 {
		if gc.evicted.Load() {
			ring.releaseCache(gc)
		}
	}
}

func (ring *groupRing) markEvictedLocked(gc *groupCache) {
	gc.evicted.Store(true)
	if gc.refCount.Load() == 0 {
		ring.releaseCache(gc)
	}
}

func (ring *groupRing) releaseCache(gc *groupCache) {
	if !gc.released.CompareAndSwap(false, true) {
		return // already released by another goroutine
	}
	ring.stages.groupReleased(gc) // generation done: drop the active-groups gauge

	// No lock: releaseCache runs at most once (released CAS above) and only when
	// refCount == 0, so no reader is observing this cache. In a single pass,
	// return each stored frame to the pool and clear its slot. Clearing the
	// pointer is what stops a later generation of this reused cache from reading
	// a stale frame in the reserve→Store window (see the count field) — it is not
	// about frame contents, which the pool resets on Get (FramePool.Get →
	// frame.Reset).
	n := int(gc.count.Load())
	for b := &gc.head; b != nil && n > 0; b = b.next.Load() {
		for i := range min(n, frameBlockSize) {
			if f := b.slots[i].Load(); f != nil {
				ring.pool.Put(f)
			}
		}
		n -= frameBlockSize
	}
	gc.resetForReuse()

	ring.gcPool.Put(gc)
}

// head returns the position of the latest group reserved, 0 before any.
func (ring *groupRing) head() ringPosition {
	return ringPosition(ring.pos.Load())
}

// earliestAvailable returns the position of the oldest group the ring holds.
func (ring *groupRing) earliestAvailable() ringPosition {
	head := ring.head()
	if head <= ringPosition(ring.size) {
		return 1
	}
	return head - ringPosition(ring.size) + 1
}

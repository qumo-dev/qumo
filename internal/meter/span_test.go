package meter

import (
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/qumo-dev/qumo/usage"
)

// keyOf is a key lookup that names kid.
func keyOf(kid string) func() (string, bool) {
	return func() (string, bool) { return kid, true }
}

// noKey is a key lookup that names none.
func noKey() (string, bool) { return "", false }

// A span reports the whole seconds its broadcast was served, between Resume
// and Pause, as a session of its own naming the broadcast and the run: an
// open, the seconds so far every SpanInterval, and a close.
func TestSpan(t *testing.T) {
	sink := &fakeSink{}
	r := newTestReporter(t, sink)
	var reported []usage.Record
	// The span runs in a bubble, so its time is exact; the reporter sends
	// over the network outside it.
	synctest.Test(t, func(t *testing.T) {
		s := r.StartSpan("/acme/cam", usage.ABRTranscodeSeconds, keyOf("k1"))
		s.Resume()
		time.Sleep(SpanInterval + time.Second) // 31 s served at the first report
		s.Pause()
		time.Sleep(time.Minute) // not served
		synctest.Wait()
		r.mu.Lock()
		for _, rec := range r.latest {
			reported = append(reported, rec)
		}
		r.mu.Unlock()
		s.Resume()
		time.Sleep(1500 * time.Millisecond)
		s.End()
		s.End() // a second End does nothing
	})
	require.NoError(t, r.Flush(t.Context()))

	require.Len(t, reported, 1)
	assert.Equal(t, map[string]int64{usage.ABRTranscodeSeconds: 31}, reported[0].Metrics, "the latest report, at 90 s, counts the 31 s served")
	batches := sink.received()
	require.Len(t, batches, 1)
	require.Equal(t, []usage.Type{usage.SessionOpen, usage.SessionClose}, []usage.Type{batches[0][0].Type, batches[0][1].Type})
	closed := batches[0][1]
	assert.Equal(t, map[string]int64{usage.ABRTranscodeSeconds: 32}, closed.Metrics, "31.0 s, then 1.5 s: 32 whole seconds")
	for _, rec := range batches[0] {
		assert.Equal(t, "k1", rec.KID)
		assert.Equal(t, "/acme/cam", rec.Broadcast)
		assert.Equal(t, r.runID, rec.Run)
		assert.NoError(t, rec.Validate())
	}
}

// A span whose key is not known yet, as before an egress's key set loads,
// counts all the same, and opens its session at the first report that finds
// the key, carrying every second served since it began.
func TestSpan_KeyFoundLater(t *testing.T) {
	sink := &fakeSink{}
	r := newTestReporter(t, sink)
	var known atomic.Bool
	key := func() (string, bool) {
		if known.Load() {
			return "k1", true
		}
		return "", false
	}
	synctest.Test(t, func(t *testing.T) {
		s := r.StartSpan("/acme/cam", usage.HLSPackageSeconds, key)
		s.Resume()
		time.Sleep(SpanInterval + time.Second) // the first report finds no key
		known.Store(true)
		time.Sleep(SpanInterval) // the second does
		s.End()
	})
	require.NoError(t, r.Flush(t.Context()))

	batches := sink.received()
	require.Len(t, batches, 1)
	require.Len(t, batches[0], 2)
	assert.Equal(t, usage.SessionOpen, batches[0][0].Type)
	assert.Equal(t, map[string]int64{usage.HLSPackageSeconds: 61}, batches[0][1].Metrics, "every second since the span began")
}

// A span with no reporter reports nothing and its methods do nothing; one
// whose key is never found reports nothing either.
func TestSpan_Nothing(t *testing.T) {
	sink := &fakeSink{}
	r := newTestReporter(t, sink)
	var nilReporter *Reporter

	s := nilReporter.StartSpan("/acme/cam", "m", keyOf("k1"))
	assert.Nil(t, s)
	assert.NotPanics(t, func() { s.Resume(); s.Pause(); s.End() })
	synctest.Test(t, func(t *testing.T) {
		s := r.StartSpan("/acme/cam", "m", noKey)
		s.Resume()
		time.Sleep(2 * SpanInterval)
		s.End()
	})
	require.NoError(t, r.Flush(t.Context()))
	assert.Empty(t, sink.received())
}

// Resuming a span that serves already keeps its start, pausing one that
// doesn't changes nothing, and a span resumed after End counts nothing more.
func TestSpan_ResumePauseEdges(t *testing.T) {
	sink := &fakeSink{}
	r := newTestReporter(t, sink)
	var s *Span
	synctest.Test(t, func(t *testing.T) {
		s = r.StartSpan("/acme/cam", usage.ABRTranscodeSeconds, keyOf("k1"))
		s.Pause() // not serving: nothing to stop
		s.Resume()
		time.Sleep(2 * time.Second)
		s.Resume() // serving already: the start stays
		time.Sleep(time.Second)
		s.Pause()
		s.Pause()
		s.End()
		s.Resume() // after End: ignored
		time.Sleep(time.Minute)
	})
	require.NoError(t, r.Flush(t.Context()))

	batches := sink.received()
	require.Len(t, batches, 1)
	require.Len(t, batches[0], 2)
	assert.Equal(t, map[string]int64{usage.ABRTranscodeSeconds: 3}, batches[0][1].Metrics)
}

package meter

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/qumo-dev/qumo/usage"
)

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
		s := r.StartSpan("k1", "/acme/cam", usage.ABRTranscodeSeconds)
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

// A span with no reporter or no key reports nothing, and its methods do
// nothing.
func TestSpan_Nothing(t *testing.T) {
	sink := &fakeSink{}
	r := newTestReporter(t, sink)
	var nilReporter *Reporter

	for _, s := range []*Span{nilReporter.StartSpan("k1", "/acme/cam", "m"), r.StartSpan("", "/acme/cam", "m")} {
		assert.Nil(t, s)
		assert.NotPanics(t, func() { s.Resume(); s.Pause(); s.End() })
	}
	require.NoError(t, r.Flush(t.Context()))
	assert.Empty(t, sink.received())
}

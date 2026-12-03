package meter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/qumo-dev/qumo/internal/reqsign/reqsigntest"
	"github.com/qumo-dev/qumo/usage"
)

// fakeSink records the batches POSTed to it and answers from a status queue:
// in order, the last repeating; empty means 200.
type fakeSink struct {
	mu       sync.Mutex
	statuses []int
	batches  [][]usage.Record
	gotAuth  string
}

func (f *fakeSink) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gotAuth = r.Header.Get("Authorization")
	var batch []usage.Record
	if err := json.NewDecoder(r.Body).Decode(&batch); err == nil {
		f.batches = append(f.batches, batch)
	}
	status := http.StatusOK
	if len(f.statuses) > 0 {
		status = f.statuses[0]
		if len(f.statuses) > 1 {
			f.statuses = f.statuses[1:]
		}
	}
	w.WriteHeader(status)
}

func (f *fakeSink) received() [][]usage.Record {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([][]usage.Record(nil), f.batches...)
}

func newTestReporter(t *testing.T, sink *fakeSink) *Reporter {
	t.Helper()
	srv := httptest.NewServer(sink)
	t.Cleanup(srv.Close)
	r, err := New(Config{Name: "test", URL: srv.URL, Token: "t"})
	require.NoError(t, err)
	return r
}

// summary is each record of batch as "type session_id" or "type kid".
func summary(batch []usage.Record) []string {
	var out []string
	for _, rec := range batch {
		id := rec.SessionID
		if rec.Type == usage.Viewers {
			id = rec.KID
		}
		out = append(out, string(rec.Type)+" "+id)
	}
	return out
}

func bytesMetrics(in, out int64) map[string]int64 {
	return map[string]int64{usage.IngressBytes: in, usage.EgressBytes: out}
}

// New takes a URL as reqsign.CheckURL does, which is tested there.
func TestNew(t *testing.T) {
	_, err := New(Config{URL: "https://usage.example/v1"})
	assert.NoError(t, err)
	_, err = New(Config{URL: "http://usage.example/v1"})
	assert.Error(t, err, "a usage URL in the clear off loopback")
}

// A session's records go out in order: opens, usage, totals, closes, each
// valid, with the bearer token.
func TestReporter_Records(t *testing.T) {
	sink := &fakeSink{}
	r := newTestReporter(t, sink)
	r.Open("s1", "k1")
	r.Open("s2", "k1")
	r.Report("s1", bytesMetrics(10, 1))
	r.Report("s1", bytesMetrics(20, 2))
	r.Total("k2", bytesMetrics(0, 7))
	r.Close("s2", bytesMetrics(5, 5), usage.ReasonClosed)

	require.NoError(t, r.Flush(context.Background()))

	batches := sink.received()
	require.Len(t, batches, 1)
	assert.Equal(t, []string{"session_open s1", "session_open s2", "usage s1", "viewers k2", "session_close s2"}, summary(batches[0]))
	for _, rec := range batches[0] {
		assert.NoError(t, rec.Validate())
	}
	assert.Equal(t, bytesMetrics(20, 2), batches[0][2].Metrics, "usage is coalesced to the latest report")
	assert.Equal(t, r.runID, batches[0][3].Run)
	assert.Equal(t, usage.ReasonClosed, batches[0][4].Reason)
	for _, rec := range batches[0] {
		assert.Equal(t, rec.TS.UTC().Truncate(time.Second), rec.TS)
	}
	assert.Equal(t, "Bearer t", sink.gotAuth)
}

func TestReporter_CloseSupersedesUsage(t *testing.T) {
	sink := &fakeSink{}
	r := newTestReporter(t, sink)
	r.Open("s1", "k1")
	r.Report("s1", bytesMetrics(10, 1))
	r.Close("s1", bytesMetrics(30, 3), usage.ReasonClosed)

	require.NoError(t, r.Flush(context.Background()))

	assert.Equal(t, []string{"session_open s1", "session_close s1"}, summary(sink.received()[0]))
}

// Usage and a close for a session not open, closed already or forgotten are
// ignored.
func TestReporter_NotOpen(t *testing.T) {
	sink := &fakeSink{}
	r := newTestReporter(t, sink)
	r.Report("nope", bytesMetrics(1, 1))
	r.Close("nope", bytesMetrics(1, 1), usage.ReasonClosed)
	r.Open("s1", "k1")
	r.Close("s1", bytesMetrics(1, 1), usage.ReasonClosed)
	r.Close("s1", bytesMetrics(2, 2), usage.ReasonClosed)
	r.Report("s1", bytesMetrics(3, 3))
	r.Open("s2", "k1")
	r.Forget("s2")
	r.Report("s2", bytesMetrics(3, 3))

	require.NoError(t, r.Flush(context.Background()))

	assert.Equal(t, []string{"session_open s1", "session_open s2", "session_close s1"}, summary(sink.received()[0]))
}

func TestReporter_FailedSendIsRetriedWithNewerUsage(t *testing.T) {
	sink := &fakeSink{statuses: []int{http.StatusBadGateway, http.StatusOK}}
	r := newTestReporter(t, sink)
	r.Open("s1", "k1")
	r.Report("s1", bytesMetrics(10, 0))
	assert.Error(t, r.Flush(context.Background()))
	r.Report("s1", bytesMetrics(20, 0))

	require.NoError(t, r.Flush(context.Background()))

	retry := sink.received()[1]
	assert.Equal(t, []string{"session_open s1", "usage s1"}, summary(retry), "the open is resent")
	assert.Equal(t, int64(20), retry[1].Metrics[usage.IngressBytes], "the newer report wins")
}

// A forgotten session's usage goes once, but not again after a failure.
func TestReporter_ForgottenUsageIsNotResent(t *testing.T) {
	sink := &fakeSink{statuses: []int{http.StatusOK, http.StatusBadGateway, http.StatusOK}}
	r := newTestReporter(t, sink)
	r.Open("s1", "k1")
	require.NoError(t, r.Flush(context.Background()))
	r.Report("s1", bytesMetrics(10, 0))
	r.Forget("s1")

	assert.Error(t, r.Flush(context.Background()))
	require.NoError(t, r.Flush(context.Background()))

	assert.Len(t, sink.received(), 2, "the open, then the usage once; nothing to resend")
	assert.Equal(t, []string{"usage s1"}, summary(sink.received()[1]))
}

// A session forgotten while a send is in flight keeps its retry: the failed
// send puts its usage back, the next flush sends it, and only a failure of
// that one loses it.
func TestReporter_ForgetDuringASend(t *testing.T) {
	sink := &fakeSink{statuses: []int{http.StatusBadGateway, http.StatusOK}}
	r := newTestReporter(t, sink)
	working := r.client
	r.client = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		r.Forget("s1")
		return nil, errors.New("down")
	})}
	r.Open("s1", "k1")
	r.Report("s1", bytesMetrics(10, 0))
	assert.Error(t, r.Flush(context.Background()))
	r.client = working

	assert.Error(t, r.Flush(context.Background()), "the retry, which fails")
	require.NoError(t, r.Flush(context.Background()))

	require.Len(t, sink.received(), 2)
	assert.Equal(t, []string{"session_open s1", "usage s1"}, summary(sink.received()[0]), "the usage is retried once")
	assert.Equal(t, []string{"session_open s1"}, summary(sink.received()[1]), "and not after its retry failed")
	assert.Empty(t, r.live)
}

func TestReporter_MetricsAreCopied(t *testing.T) {
	sink := &fakeSink{}
	r := newTestReporter(t, sink)
	reported, total, closed := bytesMetrics(1, 1), bytesMetrics(2, 2), bytesMetrics(3, 3)
	r.Open("s1", "k1")
	r.Open("s2", "k1")
	r.Report("s1", reported)
	r.Total("k1", total)
	r.Close("s2", closed, usage.ReasonClosed)
	for _, m := range []map[string]int64{reported, total, closed} {
		m[usage.IngressBytes] = 99
	}

	require.NoError(t, r.Flush(context.Background()))

	batch := sink.received()[0]
	assert.Equal(t, bytesMetrics(1, 1), batch[2].Metrics)
	assert.Equal(t, bytesMetrics(2, 2), batch[3].Metrics)
	assert.Equal(t, bytesMetrics(3, 3), batch[4].Metrics)
}

// Past the cap the oldest events are dropped, as new ones come and when a
// failed send puts its own back.
func TestReporter_EventsAreCapped(t *testing.T) {
	r := newTestReporter(t, &fakeSink{})
	for i := range maxPendingEvents + 1 {
		r.Open(fmt.Sprintf("s%d", i), "k1")
	}
	require.Len(t, r.events, maxPendingEvents)
	assert.Equal(t, "s1", r.events[0].SessionID)

	r.client = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		r.Open("during", "k1")
		return nil, errors.New("down")
	})}
	assert.Error(t, r.Flush(context.Background()))

	require.Len(t, r.events, maxPendingEvents)
	assert.Equal(t, "s2", r.events[0].SessionID)
	assert.Equal(t, "during", r.events[maxPendingEvents-1].SessionID)
}

func TestReporter_MalformedBatchIsDropped(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusUnprocessableEntity} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			sink := &fakeSink{statuses: []int{status, http.StatusOK}}
			r := newTestReporter(t, sink)
			r.Open("s1", "k1")
			require.NoError(t, r.Flush(context.Background()))
			require.NoError(t, r.Flush(context.Background()))
			assert.Len(t, sink.received(), 1)
		})
	}
}

// A rotated token (401, 403), a body over the receiver's limit (413), a
// timeout (408) or throttling (429) lose nothing: the records are kept.
func TestReporter_FailureKeepsTheRecords(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusRequestTimeout,
		http.StatusRequestEntityTooLarge, http.StatusTooManyRequests, http.StatusBadGateway} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			sink := &fakeSink{statuses: []int{status, http.StatusOK}}
			r := newTestReporter(t, sink)
			r.Open("s1", "k1")
			assert.Error(t, r.Flush(context.Background()))
			require.NoError(t, r.Flush(context.Background()))
			batches := sink.received()
			require.Len(t, batches, 2)
			assert.Equal(t, batches[0], batches[1], "the same records again")
		})
	}
}

func TestReporter_Batches(t *testing.T) {
	t.Run("a backlog goes out in batches", func(t *testing.T) {
		sink := &fakeSink{}
		r := newTestReporter(t, sink)
		for i := range 1200 {
			r.Open(fmt.Sprintf("s%d", i), "k1")
		}
		require.NoError(t, r.Flush(context.Background()))
		var sizes []int
		for _, b := range sink.received() {
			sizes = append(sizes, len(b))
		}
		assert.Equal(t, []int{500, 500, 200}, sizes)
	})

	t.Run("a failure mid-backlog resends only what wasn't sent", func(t *testing.T) {
		sink := &fakeSink{statuses: []int{http.StatusOK, http.StatusServiceUnavailable, http.StatusOK}}
		r := newTestReporter(t, sink)
		for i := range 700 {
			r.Open(fmt.Sprintf("s%d", i), "k1")
		}
		assert.Error(t, r.Flush(context.Background()))
		require.NoError(t, r.Flush(context.Background()))
		var sizes []int
		for _, b := range sink.received() {
			sizes = append(sizes, len(b))
		}
		assert.Equal(t, []int{500, 200, 200}, sizes, "the first 500 went through; the next 200 are resent once")
	})
}

func TestReporter_Totals(t *testing.T) {
	sink := &fakeSink{statuses: []int{http.StatusOK, http.StatusServiceUnavailable, http.StatusOK}}
	r := newTestReporter(t, sink)
	r.Total("k1", bytesMetrics(0, 100))
	require.NoError(t, r.Flush(context.Background()))

	r.Total("k1", bytesMetrics(0, 100))
	require.NoError(t, r.Flush(context.Background()))
	assert.Len(t, sink.received(), 1, "an unchanged total isn't sent again")

	r.Total("k1", bytesMetrics(0, 150))
	assert.Error(t, r.Flush(context.Background()))
	r.Total("k1", bytesMetrics(0, 160))
	require.NoError(t, r.Flush(context.Background()))

	batches := sink.received()
	require.Len(t, batches, 3)
	require.Len(t, batches[2], 1, "one record, not the old total and the new")
	assert.Equal(t, int64(160), batches[2][0].Metrics[usage.EgressBytes])
}

func TestReporter_EachRunHasItsOwnTotals(t *testing.T) {
	a, b := newTestReporter(t, &fakeSink{}), newTestReporter(t, &fakeSink{})
	assert.NotEqual(t, a.runID, b.runID, "a restarted server starts new totals rather than lowering old ones")
}

// Run sends every flushInterval, and once more when ctx ends.
func TestReporter_Run(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		var sent []time.Time
		var types []usage.Type
		r, err := New(Config{Name: "test", URL: "http://127.0.0.1/usage"})
		require.NoError(t, err)
		r.client = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if err := req.Context().Err(); err != nil {
				return nil, err
			}
			var batch []usage.Record
			if err := json.NewDecoder(req.Body).Decode(&batch); err != nil {
				return nil, err
			}
			mu.Lock()
			defer mu.Unlock()
			sent = append(sent, time.Now())
			for _, rec := range batch {
				types = append(types, rec.Type)
			}
			return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
		})}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		start := time.Now()
		go func() {
			defer close(done)
			r.Run(ctx)
		}()

		r.Open("s1", "k1")
		time.Sleep(flushInterval + time.Second)
		r.Close("s1", bytesMetrics(1, 1), usage.ReasonClosed)
		time.Sleep(time.Second)
		cancel()
		<-done

		assert.Equal(t, []time.Time{start.Add(flushInterval), start.Add(flushInterval + 2*time.Second)}, sent,
			"at the tick, then the close at shutdown")
		assert.Equal(t, []usage.Type{usage.SessionOpen, usage.SessionClose}, types)
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// Usage reported while a send is in flight is kept over what the failed send
// puts back.
func TestReporter_NewerUsageDuringAFailedSend(t *testing.T) {
	sink := &fakeSink{}
	r := newTestReporter(t, sink)
	working := r.client
	r.client = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		r.Report("s1", bytesMetrics(20, 0))
		return nil, errors.New("down")
	})}
	r.Open("s1", "k1")
	r.Report("s1", bytesMetrics(10, 0))
	assert.Error(t, r.Flush(context.Background()))
	r.client = working

	require.NoError(t, r.Flush(context.Background()))

	assert.Equal(t, bytesMetrics(20, 0), sink.received()[0][1].Metrics)
}

// TestReporter_SignsRequests verifies that with a Signer configured, every
// usage batch POST (including a retry after a failure) carries a valid
// request signature alongside the bearer token.
func TestReporter_SignsRequests(t *testing.T) {
	type seenReq struct {
		bearer string
		err    error
	}
	var mu sync.Mutex
	var reqs []seenReq
	statuses := []int{http.StatusServiceUnavailable, http.StatusOK}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err == nil {
			_, err = reqsigntest.Verify(r, body)
		}
		mu.Lock()
		reqs = append(reqs, seenReq{bearer: r.Header.Get("Authorization"), err: err})
		status := statuses[0]
		if len(statuses) > 1 {
			statuses = statuses[1:]
		}
		mu.Unlock()
		w.WriteHeader(status)
	}))
	defer srv.Close()

	r, err := New(Config{Name: "test", URL: srv.URL, Token: "relay-token", Signer: reqsigntest.Signer(t)})
	require.NoError(t, err)
	r.Open("s1", "k1")

	assert.Error(t, r.Flush(t.Context()))
	require.NoError(t, r.Flush(t.Context()))

	require.Len(t, reqs, 2)
	for _, got := range reqs {
		assert.NoError(t, got.err, "the signature verifies over the body sent")
		assert.Equal(t, "Bearer relay-token", got.bearer)
	}
}

package relay

import (
	"context"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"runtime/metrics"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/qumo-dev/qumo/internal/auth"
	"github.com/qumo-dev/qumo/internal/hostmem"
	"github.com/qumo-dev/qumo/token"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testMonitor is a monitor with the given watermarks over a fake line and
// memory, exporting to gauges of its own rather than the relay's.
func testMonitor(tb testing.TB, maxEgress, maxCPU, maxMemory int64) (*loadMonitor, *fakeLoad) {
	tb.Helper()
	m := newLoadMonitor(maxEgress, maxCPU, maxMemory)
	f := &fakeLoad{}
	m.egressMeter.read = f.line
	if m.memoryMeter != nil {
		m.memoryMeter.read = f.usage
	}
	m.fullGauge = prometheus.NewGauge(prometheus.GaugeOpts{Name: "test_full"})
	m.egressGauge = prometheus.NewGauge(prometheus.GaugeOpts{Name: "test_egress_kbps"})
	m.cpuGauge = prometheus.NewGauge(prometheus.GaugeOpts{Name: "test_host_cpu_percent"})
	m.memoryGauge = prometheus.NewGauge(prometheus.GaugeOpts{Name: "test_memory_percent"})
	m.lineSent = prometheus.NewCounter(prometheus.CounterOpts{Name: "test_line_sent_bytes_total"})
	return m, f
}

func TestLimit_Judge(t *testing.T) {
	tests := map[string]struct {
		max      int64
		wasFull  bool
		value    int64
		wantFull bool
	}{
		"no limit":                    {max: 0, wasFull: true, value: 1 << 40, wantFull: false},
		"below the watermark":         {max: 100, value: 99, wantFull: false},
		"at the watermark":            {max: 100, value: 100, wantFull: true},
		"full stays full above 90%":   {max: 100, wasFull: true, value: 91, wantFull: true},
		"full has room again at 90%":  {max: 100, wasFull: true, value: 90, wantFull: false},
		"room stays room up to below": {max: 100, value: 95, wantFull: false},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			l := limit{max: tt.max, full: tt.wasFull}

			l.judge(tt.value)

			assert.Equal(t, tt.wantFull, l.full)
		})
	}
}

func TestLimit_Refuses(t *testing.T) {
	tests := map[string]struct {
		max   int64
		value int64
		want  bool
	}{
		"no limit":                            {max: 0, value: 1 << 40, want: false},
		"at the watermark, below the ceiling": {max: 100, value: 109, want: false},
		"at the ceiling":                      {max: 100, value: 110, want: true},
		"a tenth rounds up":                   {max: 15, value: 16, want: false},
		"a tenth rounded up is the ceiling":   {max: 15, value: 17, want: true},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			got := limit{max: tt.max}.refuses(tt.value)

			assert.Equal(t, tt.want, got)
		})
	}
}

func TestRetryAfter(t *testing.T) {
	tests := map[string]struct {
		d    time.Duration
		want string
	}{
		"whole seconds":        {d: 15 * time.Second, want: "15"},
		"a fraction rounds up": {d: 1500 * time.Millisecond, want: "2"},
		"zero":                 {d: 0, want: "0"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tt.want, retryAfter(tt.d))
		})
	}
}

// lineTicks has m's line send kbps for n ticks from *at, judging each.
func lineTicks(tb testing.TB, m *loadMonitor, line *fakeLoad, at *time.Time, kbps uint64, n int) {
	tb.Helper()
	for range n {
		*at = at.Add(loadTick)
		line.sentBytes += kbps * 1000 / 8 * uint64(loadTick/time.Second)
		m.tick(*at)
	}
}

func TestLoadMonitor_Tick_EgressRate(t *testing.T) {
	m, line := testMonitor(t, 0, 0, 0)
	at := time.Unix(1_000_000, 0)
	m.tick(at)

	// A burst of the first seconds is not the rate: it is known only once the
	// readings span the window.
	lineTicks(t, m, line, &at, 5000, int(loadWindow/loadTick)-1)
	assert.True(t, math.IsNaN(testutil.ToFloat64(m.egressGauge)), "readings short of the window have no rate")
	lineTicks(t, m, line, &at, 5000, 1)
	assert.Equal(t, 5000.0, testutil.ToFloat64(m.egressGauge))

	// Past the window, the rate spans the window only: the readings before it
	// are dropped but the newest at its start.
	lineTicks(t, m, line, &at, 1000, 2*int(loadWindow/loadTick))
	assert.Equal(t, 1000.0, testutil.ToFloat64(m.egressGauge))
	assert.LessOrEqual(t, len(m.egressMeter.readings), int(loadWindow/loadTick)+1, "readings are bounded by the window")
}

func TestLoadMonitor_Tick_FullAndRefusingOnEgress(t *testing.T) {
	m, line := testMonitor(t, 1000, 0, 0) // full at 1,000 kbit/s, refusing from 1,100
	at := time.Unix(1_000_000, 0)
	// step sends kbps for one tick and judges.
	step := func(kbps uint64) {
		at = at.Add(loadTick)
		line.sentBytes += kbps * 1000 / 8 * uint64(loadTick/time.Second)
		m.tick(at)
	}
	m.tick(at)

	// The rate is over the window, so a burst shows gradually. Drive it to a
	// steady 1,050 kbit/s: full, still admitting.
	for range 6 {
		step(1050)
	}
	assert.True(t, m.full.Load(), "at the watermark the relay is full")
	assert.True(t, admits(m), "below the ceiling it still admits")
	assert.Equal(t, 1.0, testutil.ToFloat64(m.fullGauge))

	for range 6 {
		step(1200)
	}
	assert.False(t, admits(m), "at the ceiling it refuses")

	for range 6 {
		step(950)
	}
	assert.True(t, m.full.Load(), "above 90% of the watermark it stays full")
	assert.True(t, admits(m), "below the ceiling it admits again")

	for range 6 {
		step(800)
	}
	assert.False(t, m.full.Load(), "at 90% or less it has room again")
	assert.Equal(t, 0.0, testutil.ToFloat64(m.fullGauge))
}

// A missed reading of the line leaves the last rate standing, so one failed
// read does not let a burst in; a whole window without one is not judged:
// the relay admits rather than refuse everyone on a reading nobody took.
func TestLoadMonitor_Tick_LineUnreadable(t *testing.T) {
	m, line := testMonitor(t, 1000, 0, 0)
	at := time.Unix(1_000_000, 0)
	m.tick(at)
	lineTicks(t, m, line, &at, 2000, 6)
	require.False(t, admits(m))

	line.lineErr = errors.New("no default route")
	lineTicks(t, m, line, &at, 0, 1)
	assert.False(t, admits(m), "one missed reading: it still refuses")
	assert.Equal(t, 2000.0, testutil.ToFloat64(m.egressGauge))

	lineTicks(t, m, line, &at, 0, int(loadWindow/loadTick))
	assert.True(t, admits(m), "a window with no reading: not judged")
	assert.False(t, m.full.Load())
	assert.True(t, math.IsNaN(testutil.ToFloat64(m.egressGauge)))

	// The window starts over: a rate never spans time nobody measured.
	line.lineErr = nil
	lineTicks(t, m, line, &at, 2000, 1)
	assert.True(t, math.IsNaN(testutil.ToFloat64(m.egressGauge)), "the window starts over")
}

// A counter is compared only with the same interface's: when the default
// route moves to another interface, or the counter goes back (a reset), the
// window starts over, rather than read the difference as a rate.
func TestLoadMonitor_Tick_LineRestarts(t *testing.T) {
	tests := map[string]struct {
		iface string
		sent  uint64
	}{
		"the default route moved to an interface that sent more": {iface: "eth1", sent: 4 << 40},
		"the default route moved to an interface that sent less": {iface: "eth1", sent: 0},
		"the counter went back":                                  {iface: "eth0", sent: 0},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			m, line := testMonitor(t, 1000, 0, 0)
			line.iface = "eth0"
			at := time.Unix(1_000_000, 0)
			line.sentBytes = 50 << 30
			m.tick(at)
			lineTicks(t, m, line, &at, 500, int(loadWindow/loadTick))
			require.Equal(t, 500.0, testutil.ToFloat64(m.egressGauge))

			line.iface, line.sentBytes = tt.iface, tt.sent
			lineTicks(t, m, line, &at, 500, 1)

			assert.True(t, math.IsNaN(testutil.ToFloat64(m.egressGauge)), "no rate until the window spans the new counter")
			assert.True(t, admits(m))
			lineTicks(t, m, line, &at, 500, int(loadWindow/loadTick))
			assert.Equal(t, 500.0, testutil.ToFloat64(m.egressGauge))
		})
	}
}

func TestLoadMonitor_Tick_FullAndRefusingOnMemory(t *testing.T) {
	m, mem := testMonitor(t, 0, 0, 80) // full at 80%, refusing from 88, room again at 72
	at := time.Unix(1_000_000, 0)
	// use sets the working set to percent of a 1 GiB limit and judges.
	use := func(percent uint64) {
		mem.memory = hostmem.Usage{Used: percent << 30 / 100, Limit: 1 << 30}
		at = at.Add(loadTick)
		m.tick(at)
	}

	use(70)
	assert.False(t, m.full.Load(), "below the watermark there is room")
	assert.Equal(t, 69.0, testutil.ToFloat64(m.memoryGauge), "rounded down")

	use(81)
	assert.True(t, m.full.Load(), "at the watermark the relay is full")
	assert.True(t, admits(m), "below the ceiling it still admits")

	use(89)
	assert.False(t, admits(m), "at the ceiling it refuses, at once: memory is a level")

	use(75)
	assert.True(t, admits(m))
	assert.True(t, m.full.Load(), "above 90% of the watermark it stays full")

	use(72)
	assert.False(t, m.full.Load(), "at 90% or less it has room again")
}

// A missed reading of the memory leaves the last share standing, so one
// failed read does not let a burst in; a whole window without one is not
// judged: a relay that can't read its memory admits.
func TestLoadMonitor_Tick_MemoryUnreadable(t *testing.T) {
	m, mem := testMonitor(t, 0, 0, 80)
	at := time.Unix(1_000_000, 0)
	mem.memory = hostmem.Usage{Used: 95, Limit: 100}
	m.tick(at)
	require.False(t, admits(m))

	mem.memoryErr = errors.New("cgroup gone")
	at = at.Add(loadTick)
	m.tick(at)
	assert.False(t, admits(m), "one missed reading: it still refuses")
	assert.Equal(t, 95.0, testutil.ToFloat64(m.memoryGauge))

	m.tick(at.Add(loadWindow))
	assert.True(t, admits(m), "a window with no reading: not judged")
	assert.False(t, m.full.Load())
	assert.True(t, math.IsNaN(testutil.ToFloat64(m.memoryGauge)))
}

// The heap Go holds free after a spike, not yet returned, is room: new
// sessions reuse it. Without this a relay whose viewers have left would read
// as nearly full for the minutes the runtime takes to return it.
func TestLessHeapFree(t *testing.T) {
	tests := map[string]struct {
		used, heapFree uint64
		want           uint64
	}{
		"after a spike: most of it free heap": {used: 900, heapFree: 700, want: 200},
		"no free heap":                        {used: 900, heapFree: 0, want: 900},
		"free heap past the cgroup's figure":  {used: 100, heapFree: 300, want: 0},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			got := lessHeapFree(hostmem.Usage{Used: tt.used, Limit: 1000}, tt.heapFree)

			assert.Equal(t, hostmem.Usage{Used: tt.want, Limit: 1000}, got)
		})
	}
}

// The runtime reports the metric heapFreeBytes reads: were it renamed,
// heapFreeBytes would read 0 and the relay would count its free heap as used.
func TestHeapFreeMetric_Reported(t *testing.T) {
	s := []metrics.Sample{{Name: heapFreeMetric}}
	metrics.Read(s)

	assert.Equal(t, metrics.KindUint64, s[0].Value.Kind(), "%s is a metric this Go reports", heapFreeMetric)
}

// Without a memory watermark the relay's memory decides nothing and is not
// reported, however full.
func TestLoadMonitor_Tick_NoMemoryWatermark(t *testing.T) {
	m, mem := testMonitor(t, 0, 0, 0)
	mem.memory = hostmem.Usage{Used: 99, Limit: 100}

	m.tick(time.Unix(1_000_000, 0))

	assert.False(t, m.full.Load())
	assert.True(t, math.IsNaN(testutil.ToFloat64(m.memoryGauge)))
}

// A place is given back once, however often release is called.
func TestLoadMonitor_Reserve_ReleaseOnce(t *testing.T) {
	m, _ := testMonitor(t, 0, 0, 0)
	releases := holdPlaces(t, m, "a", 3)

	releases[0]()
	releases[0]()

	assert.Equal(t, 2, m.clients())
}

// holdPlaces takes n places for tenant in m, and returns their releases.
func holdPlaces(tb testing.TB, m *loadMonitor, tenant string, n int) []func() {
	tb.Helper()
	releases := make([]func(), 0, n)
	for range n {
		release, err := m.reserve(newSessionID(), tenant)
		require.NoError(tb, err)
		releases = append(releases, release)
	}
	return releases
}

// shareMonitor is a test monitor with a memory watermark at 80%, its
// ceiling at 88%, judged by the test's ticks alone.
func shareMonitor(tb testing.TB) (*loadMonitor, *fakeLoad) {
	tb.Helper()
	return testMonitor(tb, 0, 0, 80)
}

// useMemory has m's relay use percent of its memory, and judges it: 85 is
// full below the ceiling, 95 at the ceiling, 50 room.
func useMemory(tb testing.TB, m *loadMonitor, load *fakeLoad, percent uint64) {
	tb.Helper()
	load.memory = hostmem.Usage{Used: percent, Limit: 100}
	m.tick(time.Unix(1_000_000, 0))
}

// A full relay is shared, not capped: the tenant holding its share or more
// is refused, one holding less, or a newcomer, still gets in.
func TestLoadMonitor_Reserve_FairShareWhenFull(t *testing.T) {
	tests := map[string]struct {
		held   map[string]int
		tenant string
		want   error
	}{
		"the tenant holding the most is refused":            {held: map[string]int{"big": 90, "small": 10}, tenant: "big", want: errShare},
		"a tenant below its share gets in":                  {held: map[string]int{"big": 90, "small": 10}, tenant: "small"},
		"a newcomer gets in":                                {held: map[string]int{"big": 90, "small": 10}, tenant: "new"},
		"a tenant alone may take the relay":                 {held: map[string]int{"only": 500}, tenant: "only"},
		"equal shares refuse the next of either":            {held: map[string]int{"a": 50, "b": 50}, tenant: "a", want: errShare},
		"a session with no tenant yet is not judged":        {held: map[string]int{"": 80, "a": 20}, tenant: ""},
		"sessions with no tenant yet shrink no one's share": {held: map[string]int{"a": 60, "b": 40, "": 5}, tenant: "b"},
		"nor make a tenant alone share":                     {held: map[string]int{"a": 90, "": 50}, tenant: "a"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			m, load := shareMonitor(t)
			for tenant, n := range tt.held {
				holdPlaces(t, m, tenant, n)
			}
			useMemory(t, m, load, 85)

			_, err := m.reserve(newSessionID(), tt.tenant)

			assert.ErrorIs(t, err, tt.want)
			if tt.want != nil {
				assert.ErrorIs(t, err, errFull, "to the client a share refusal is full")
			}
		})
	}
}

// An anonymous session is counted without a tenant until its first ticket
// names one; its place then moves to that tenant, and the share judges the
// sessions after it by where they all are now. Moving refuses nothing.
func TestLoadMonitor_Retenant(t *testing.T) {
	m, load := shareMonitor(t)
	holdPlaces(t, m, "org-1", 10)
	anon := newSessionID()
	release, err := m.reserve(anon, "")
	require.NoError(t, err)
	useMemory(t, m, load, 85)
	_, err = m.reserve(newSessionID(), "org-1")
	require.NoError(t, err, "org-1 is the only tenant: the anonymous session is no one's")

	require.NoError(t, m.retenant(anon, "org-2"))

	_, err = m.reserve(newSessionID(), "org-1")
	assert.ErrorIs(t, err, errShare, "org-1 holds 11 of 12, with org-2 holding the other")
	gotIn, err := m.reserve(newSessionID(), "org-2")
	assert.NoError(t, err, "org-2 holds 1 of 12: below its share")
	gotIn()

	release()
	_, err = m.reserve(newSessionID(), "org-1")
	assert.NoError(t, err, "the release came off org-2, where the place was: org-1 is alone again")

	require.NoError(t, m.retenant("gone", "org-3"))
	_, err = m.reserve(newSessionID(), "org-1")
	assert.NoError(t, err, "a session that has ended is not moved: org-3 holds nothing")
}

// The first ticket of a session that connected without a credential is
// judged as a connect with one is, so connecting without one first does not
// get past the share; a refused ticket leaves the place no one's, and with
// room there are no shares.
func TestLoadMonitor_Retenant_JudgedByShare(t *testing.T) {
	m, load := shareMonitor(t)
	holdPlaces(t, m, "big", 90)
	holdPlaces(t, m, "small", 10)
	for _, id := range []string{"anon-1", "anon-2"} {
		_, err := m.reserve(id, "")
		require.NoError(t, err)
	}
	useMemory(t, m, load, 85)

	assert.ErrorIs(t, m.retenant("anon-1", "big"), errShare)
	assert.NoError(t, m.retenant("anon-1", "small"), "refused, the place stayed no one's and can still move")

	useMemory(t, m, load, 50)
	assert.NoError(t, m.retenant("anon-2", "big"), "with room there are no shares")
}

// Shares matter only while the relay is full; at a resource's ceiling every
// tenant is refused.
func TestLoadMonitor_Reserve_ShareOnlyWhenFull(t *testing.T) {
	m, load := shareMonitor(t)
	holdPlaces(t, m, "big", 90)
	holdPlaces(t, m, "small", 10)
	useMemory(t, m, load, 50)

	_, err := m.reserve(newSessionID(), "big")
	require.NoError(t, err, "with room there are no shares")

	useMemory(t, m, load, 95)
	_, err = m.reserve(newSessionID(), "new")
	assert.ErrorIs(t, err, errFull)
	assert.NotErrorIs(t, err, errShare, "at the ceiling it is full for everyone")
}

// A session ending gives its tenant's share back.
func TestLoadMonitor_Reserve_ReleaseRestoresShare(t *testing.T) {
	m, load := shareMonitor(t)
	releases := holdPlaces(t, m, "a", 50)
	holdPlaces(t, m, "b", 50)
	useMemory(t, m, load, 85)
	_, err := m.reserve(newSessionID(), "a")
	require.ErrorIs(t, err, errShare)

	releases[0]()
	releases[1]()

	_, err = m.reserve(newSessionID(), "a")
	assert.NoError(t, err, "48 of 98 is below an equal share of 49")
}

// A tenant whose last session ended no longer counts among the tenants a
// full relay is shared between: the one left is alone, and may take it all.
func TestLoadMonitor_Reserve_DepartedTenantHoldsNoShare(t *testing.T) {
	m, load := shareMonitor(t)
	gone := holdPlaces(t, m, "a", 2)
	holdPlaces(t, m, "b", 8)
	useMemory(t, m, load, 85)
	_, err := m.reserve(newSessionID(), "b")
	require.ErrorIs(t, err, errShare, "b holds 8 of 10, past an equal share with a")

	gone[0]()
	gone[1]()

	_, err = m.reserve(newSessionID(), "b")
	assert.NoError(t, err, "with a gone, b is alone on the relay")
}

func TestLoadMonitor_Reserve_NilMonitor(t *testing.T) {
	var m *loadMonitor

	release, err := m.reserve(newSessionID(), "a")

	assert.NoError(t, err, "a server without a monitor admits")
	release()
}

// swapLoad gives srv, once init has run, a share monitor of its own in place
// of the one init started, whose ticks read the host: only the test judges
// it.
func swapLoad(tb testing.TB, srv *Server) (*loadMonitor, *fakeLoad) {
	tb.Helper()
	srv.init()
	m, load := shareMonitor(tb)
	srv.load = m
	return m, load
}

// A tenant's session refused its share, after its credential was checked,
// leaves nothing recorded: no place and no usage session.
func TestServer_AdmitClient_ShareRefusal(t *testing.T) {
	keys := newTicketTestKeys(t)
	g, err := keys.verifier.FirstTicket(signTest(t, keys.session, token.Grant{Root: "/acme/live/", Subscribe: []string{"/"}}))
	require.NoError(t, err)
	srv := newTestServer("127.0.0.1:0")
	srv.Config = &Config{}
	srv.Authorize = func(context.Context, auth.Request) (*auth.Grant, error) { return g, nil }
	t.Cleanup(func() { assert.NoError(t, srv.Close()) })
	m, load := swapLoad(t, srv)
	holdPlaces(t, m, g.Tenant(), 10)
	holdPlaces(t, m, "other", 1)
	useMemory(t, m, load, 85)
	refused := metricSessionsRefused.WithLabelValues(refusalShare)

	delta := counterDelta(t, func() {
		_, _, err = srv.admitClient(t.Context(), auth.Request{Event: auth.EventConnect, ID: newSessionID()})
	}, refused)

	assert.ErrorIs(t, err, errFull)
	assert.Equal(t, refusalFull, refusalReason(err), "the client is told the relay is full")
	assert.Equal(t, 1.0, delta)
	assert.Equal(t, 11, m.clients(), "the refused session took no place")
}

// A place refused after the credential was checked is recorded as what
// refused it: share for a tenant past its share, full for a ceiling the relay
// reached during the check, not share for both.
func TestServer_Admit_PlaceRefusalOutcome(t *testing.T) {
	tests := map[string]struct {
		placeErr error
		want     string
	}{
		"its tenant's share":             {placeErr: errShare, want: authShare},
		"a ceiling reached in the check": {placeErr: errFull, want: authFull},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			srv := newTestServer("127.0.0.1:0")
			srv.Authorize = admitUnchecked
			t.Cleanup(func() { assert.NoError(t, srv.Close()) })
			srv.init()
			result := metricAuthRequests.WithLabelValues(auth.EventConnect, tt.want)

			var err error
			delta := counterDelta(t, func() {
				_, err = srv.admit(t.Context(), auth.Request{Event: auth.EventConnect}, func(*auth.Grant) error { return tt.placeErr })
			}, result)

			assert.ErrorIs(t, err, tt.placeErr)
			assert.Equal(t, 1.0, delta)
		})
	}
}

func TestServer_AdmitClient(t *testing.T) {
	tests := map[string]struct {
		authErr     error
		wantClients int
	}{
		"admitted holds its place":  {wantClients: 1},
		"refused gives it back":     {authErr: auth.RefusedError{Status: http.StatusForbidden}, wantClients: 0},
		"unavailable gives it back": {authErr: errors.New("no key set loaded yet"), wantClients: 0},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			fake := &fakeAuth{err: tt.authErr}
			srv := newTestServer("127.0.0.1:0")
			srv.Config = &Config{}
			srv.Authorize = fake.authorize
			t.Cleanup(func() { assert.NoError(t, srv.Close()) })
			srv.init()

			_, release, err := srv.admitClient(t.Context(), auth.Request{Event: auth.EventConnect})

			if tt.authErr != nil {
				assert.ErrorIs(t, err, tt.authErr)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tt.wantClients, srv.load.clients())
			release()
			assert.Zero(t, srv.load.clients(), "release gives back what was held")
		})
	}
}

func TestServer_HandleWebTransport_Full(t *testing.T) {
	tests := map[string]struct {
		request func() *http.Request
	}{
		"a WebTransport upgrade": {request: func() *http.Request {
			req := httptest.NewRequest(http.MethodGet, "https://relay.example/acme/app?jwt=a.b.c", nil)
			req.Method = http.MethodConnect
			return req
		}},
		"a WebSocket upgrade": {request: func() *http.Request { return webSocketUpgrade("/acme/app?jwt=a.b.c") }},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			fake := &fakeAuth{}
			srv := newWebSocketTestServer(t, fake)
			m, load := swapLoad(t, srv)
			useMemory(t, m, load, 95) // a resource at its ceiling
			rec := httptest.NewRecorder()
			refused := metricSessionsRefused.WithLabelValues(refusalFull)

			delta := counterDelta(t, func() { srv.HandleWebTransport(rec, tt.request()) }, refused)

			assert.Equal(t, http.StatusServiceUnavailable, rec.Code, "refused before the upgrade")
			assert.Equal(t, "15", rec.Header().Get("Retry-After"), "whole seconds")
			assert.Empty(t, fake.received(), "a full relay refuses before asking")
			assert.Equal(t, 1.0, delta)
			assert.Zero(t, m.clients(), "a refused session takes no place")
		})
	}
}

// A server built without a Config has no limits.
func TestServer_AdmitClient_NoConfig(t *testing.T) {
	srv := newTestServer("127.0.0.1:0")
	srv.Authorize = admitUnchecked
	t.Cleanup(func() { assert.NoError(t, srv.Close()) })
	srv.init()

	_, _, err := srv.admitClient(t.Context(), auth.Request{Event: auth.EventConnect})

	assert.NoError(t, err)
}

// A relay stops at startup on a watermark it can't read, rather than run
// with no limit it was not told to.
func TestRun_RefusesInvalidWatermark(t *testing.T) {
	tests := map[string]struct {
		key, value string
	}{
		"egress negative":         {key: "MAX_EGRESS_KBPS", value: "-1"},
		"egress with a unit":      {key: "MAX_EGRESS_KBPS", value: "80M"},
		"CPU past the highest":    {key: "MAX_CPU_PERCENT", value: "91"},
		"memory past the highest": {key: "MAX_MEMORY_PERCENT", value: "91"},
		"memory not a number":     {key: "MAX_MEMORY_PERCENT", value: "lots"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Setenv("MAX_EGRESS_KBPS", "")
			t.Setenv("MAX_CPU_PERCENT", "")
			t.Setenv("MAX_MEMORY_PERCENT", "")
			t.Setenv(tt.key, tt.value)

			err := Run(nil)

			assert.ErrorContains(t, err, "invalid "+tt.key)
		})
	}
}

func TestLoadMonitor_ExportWatermarks(t *testing.T) {
	tests := map[string]struct {
		maxEgress, maxCPU, maxMemory int64
		want                         map[string]float64
	}{
		"all set": {
			maxEgress: 75000, maxCPU: 70, maxMemory: 80,
			want: map[string]float64{"egress_kbps": 75000, "host_cpu_percent": 70, "memory_percent": 80},
		},
		"egress only": {
			maxEgress: 75000,
			want:      map[string]float64{"egress_kbps": 75000},
		},
		"none set": {want: map[string]float64{}},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			g := prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "test_watermark"}, []string{"resource"})
			m, _ := testMonitor(t, tt.maxEgress, tt.maxCPU, tt.maxMemory)

			m.exportWatermarks(g)

			// Counted before reading: reading a series by its label creates it.
			assert.Equal(t, len(tt.want), testutil.CollectAndCount(g), "an unset watermark has no series")
			for r, v := range tt.want {
				assert.Equal(t, v, testutil.ToFloat64(g.WithLabelValues(r)), r)
			}
		})
	}
}

func TestLoadMonitor_Tick_LineSent(t *testing.T) {
	m, f := testMonitor(t, 0, 0, 0)
	start := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
	f.iface, f.sentBytes = "eth0", 1000

	// The first reading is a baseline: nothing sent is known yet.
	m.tick(start)
	assert.Zero(t, testutil.ToFloat64(m.lineSent))

	f.sentBytes = 5000
	m.tick(start.Add(2 * time.Second))
	assert.Equal(t, 4000.0, testutil.ToFloat64(m.lineSent))

	// A failed read counts nothing.
	f.lineErr = errors.New("no default route")
	m.tick(start.Add(4 * time.Second))
	assert.Equal(t, 4000.0, testutil.ToFloat64(m.lineSent))

	// Across a change of interface nothing is counted; after it, the new
	// interface's bytes are.
	f.lineErr, f.iface, f.sentBytes = nil, "eth1", 100
	m.tick(start.Add(6 * time.Second))
	assert.Equal(t, 4000.0, testutil.ToFloat64(m.lineSent))
	f.sentBytes = 600
	m.tick(start.Add(8 * time.Second))
	assert.Equal(t, 4500.0, testutil.ToFloat64(m.lineSent))
}

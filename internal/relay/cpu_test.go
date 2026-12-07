package relay

import (
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/qumo-dev/qumo/internal/hostcpu"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeHost is a host whose CPU a test keeps busy, and whose time goes by as
// the test steps it. Its times start well past zero, as a host's do.
type fakeHost struct {
	at    time.Time
	times hostcpu.Times
	err   error
}

func newTestHost() *fakeHost {
	return &fakeHost{at: time.Unix(1_000_000, 0), times: hostcpu.Times{0: 900_000, 3: 100_000}}
}

func (f *fakeHost) read() (hostcpu.Times, error) {
	if f.err != nil {
		return hostcpu.Times{}, f.err
	}
	return f.times, nil
}

// pass lets d go by, percent busy.
func (f *fakeHost) pass(d time.Duration, percent uint64) {
	ticks := uint64(d / time.Second)
	f.at = f.at.Add(d)
	f.times[0] += percent * ticks
	f.times[3] += (100 - percent) * ticks
}

// windowTicks is the ticks a window spans.
const windowTicks = int(loadWindow / loadTick)

func TestCPUMeter_Measure_UnknownUntilAWindow(t *testing.T) {
	host := newTestHost()
	m := &cpuMeter{read: host.read}

	for i := range windowTicks {
		_, known := m.measure(host.at)
		assert.False(t, known, "after %v", time.Duration(i)*loadTick)
		host.pass(loadTick, 100)
	}

	percent, known := m.measure(host.at)
	assert.True(t, known, "the readings span a window")
	assert.Equal(t, int64(100), percent)
}

func TestCPUMeter_Measure_OverTheWindow(t *testing.T) {
	host := newTestHost()
	m := &cpuMeter{read: host.read}
	m.measure(host.at)
	for range 3 * windowTicks {
		host.pass(loadTick, 50)
		m.measure(host.at)
	}

	host.pass(loadTick, 100)
	percent, _ := m.measure(host.at)

	assert.Equal(t, int64(60), percent, "(4 * 50% + 100%) / 5")
	assert.LessOrEqual(t, len(m.readings), windowTicks+1, "readings are bounded by the window")
}

// settled is a meter that knows its host is percent busy.
func settled(t *testing.T, percent uint64) (*cpuMeter, *fakeHost) {
	t.Helper()
	host := newTestHost()
	m := &cpuMeter{read: host.read}
	m.measure(host.at)
	for range windowTicks {
		host.pass(loadTick, percent)
		m.measure(host.at)
	}
	got, known := m.measure(host.at)
	require.True(t, known)
	require.Equal(t, int64(percent), got)
	return m, host
}

func TestCPUMeter_Measure_MissedReadings(t *testing.T) {
	m, host := settled(t, 50)
	// The last 2 s before the readings stop are unlike the rest: the share
	// must not turn into theirs as the readings age.
	host.pass(loadTick, 100)
	m.measure(host.at)

	host.err = errors.New("gone")
	for range windowTicks - 1 {
		host.pass(loadTick, 0)
		percent, known := m.measure(host.at)
		assert.True(t, known)
		assert.Equal(t, int64(60), percent, "the last share stands")
	}
	host.pass(loadTick, 0)
	_, known := m.measure(host.at)
	assert.False(t, known, "a whole window without a reading")
}

func TestCPUMeter_Measure_ReadableAgain(t *testing.T) {
	m, host := settled(t, 95)
	host.err = errors.New("gone")
	for range 10 * windowTicks {
		host.pass(loadTick, 95)
		m.measure(host.at)
	}

	host.err = nil
	for range windowTicks {
		_, known := m.measure(host.at)
		assert.False(t, known, "what nobody measured is in no share")
		host.pass(loadTick, 10)
	}

	percent, known := m.measure(host.at)
	assert.True(t, known)
	assert.Equal(t, int64(10), percent)
}

func TestCPUMeter_Measure_FirstReadingMissed(t *testing.T) {
	host := newTestHost()
	m := &cpuMeter{read: host.read}
	host.err = errors.New("gone")
	m.measure(host.at)
	host.err = nil

	for range windowTicks {
		host.pass(loadTick, 10)
		_, known := m.measure(host.at)
		assert.False(t, known)
	}

	host.pass(loadTick, 10)
	percent, known := m.measure(host.at)
	assert.True(t, known)
	assert.Equal(t, int64(10), percent, "not the 90% since the host booted")
}

func TestCPUMeter_Measure_TimesStandStill(t *testing.T) {
	m, host := settled(t, 95)

	for range windowTicks + 1 {
		host.at = host.at.Add(loadTick)
		m.measure(host.at)
	}

	_, known := m.measure(host.at)
	assert.False(t, known, "times that do not move say nothing")
}

// cpuMonitor is a monitor with a CPU watermark of 75 (refusing from 83, room
// again at 67) over a fake host, and a step that ticks it through a whole
// window at the given percent busy.
func cpuMonitor(t *testing.T) (*loadMonitor, *fakeHost, func(percent uint64)) {
	t.Helper()
	m, _ := testMonitor(0, 75, 0)
	m.fullGauge = prometheus.NewGauge(prometheus.GaugeOpts{Name: "test_full"})
	m.cpuGauge = prometheus.NewGauge(prometheus.GaugeOpts{Name: "test_host_cpu_percent"})
	host := newTestHost()
	require.NotNil(t, m.cpuMeter)
	m.cpuMeter.read = host.read
	m.tick(host.at)
	return m, host, func(percent uint64) {
		for range windowTicks {
			host.pass(loadTick, percent)
			m.tick(host.at)
		}
	}
}

// admits reports whether m gives a session of a tenant alone a place, and
// gives it back.
func admits(m *loadMonitor) bool {
	release, err := m.reserve(sessionID(), "")
	if err == nil {
		release()
	}
	return err == nil
}

func TestLoadMonitor_Tick_FullAndRefusingOnCPU(t *testing.T) {
	m, _, step := cpuMonitor(t)

	step(69)
	assert.False(t, m.full.Load(), "below the watermark there is room")
	assert.Equal(t, 69.0, testutil.ToFloat64(m.cpuGauge))

	step(82)
	assert.True(t, m.full.Load(), "at the watermark the relay is full")
	assert.True(t, admits(m), "below the ceiling it still admits")
	assert.Equal(t, 1.0, testutil.ToFloat64(m.fullGauge))

	step(83)
	assert.False(t, admits(m), "at the ceiling it refuses")

	step(70)
	assert.True(t, admits(m), "below the ceiling it admits again")
	assert.True(t, m.full.Load(), "above 90% of the watermark it stays full")

	step(67)
	assert.False(t, m.full.Load(), "at 90% or less it has room again")
}

// The clients of a relay that restarts all connect at once, which is its
// busiest moment: it is not judged by less than a window.
func TestLoadMonitor_Tick_CPUBurstAtStart(t *testing.T) {
	m, host, _ := cpuMonitor(t)

	for range windowTicks - 1 {
		host.pass(loadTick, 100)
		m.tick(host.at)
		assert.True(t, admits(m))
		assert.False(t, m.full.Load())
		assert.True(t, math.IsNaN(testutil.ToFloat64(m.cpuGauge)), "not known yet")
	}

	host.pass(loadTick, 100)
	m.tick(host.at)
	assert.False(t, admits(m), "a whole window at 100%")
}

func TestLoadMonitor_Tick_CPUUnreadable(t *testing.T) {
	m, host, step := cpuMonitor(t)
	step(95)
	require.False(t, admits(m))

	host.err = errors.New("gone")
	host.pass(loadTick, 95)
	m.tick(host.at)
	assert.False(t, admits(m), "one reading missed: it still refuses")

	step(95)
	assert.True(t, admits(m), "a relay that can't tell how busy its host is admits")
	assert.False(t, m.full.Load())
	assert.True(t, math.IsNaN(testutil.ToFloat64(m.cpuGauge)))
}

func TestLoadMonitor_Tick_NoCPUWatermark(t *testing.T) {
	m, _ := testMonitor(0, 0, 0)
	m.cpuGauge = prometheus.NewGauge(prometheus.GaugeOpts{Name: "test_host_cpu_percent"})

	m.tick(time.Unix(1_000_000, 0))

	assert.Nil(t, m.cpuMeter, "without a watermark nothing is read")
	assert.True(t, math.IsNaN(testutil.ToFloat64(m.cpuGauge)))
	assert.False(t, m.full.Load())
}

// A busy host refuses a client at connect as the other watermarks do, before
// its credential is asked about.
func TestServer_HandleWebTransport_FullOnCPU(t *testing.T) {
	fake := &fakeAuth{}
	srv := newWebSocketTestServer(t, fake)
	srv.init()
	m, _, step := cpuMonitor(t)
	srv.load = m
	step(95)
	rec := httptest.NewRecorder()
	refused := metricSessionsRefused.WithLabelValues(refusalFull)

	delta := counterDelta(t, func() { srv.HandleWebTransport(rec, webSocketUpgrade("/acme/app?jwt=a.b.c")) }, refused)

	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	assert.Empty(t, fake.received())
	assert.Equal(t, 1.0, delta)
}

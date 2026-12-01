package relay

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseCPUTimes(t *testing.T) {
	tests := map[string]struct {
		stat    string
		want    cpuTimes
		wantErr bool
	}{
		"steal is busy, guest is not counted twice": {
			stat: "cpu  1 2 4 100 50 8 16 32 1000 1000\ncpu0 9 9 9 9 9 9 9 9 9 9\n",
			want: cpuTimes{busy: 1 + 2 + 4 + 8 + 16 + 32, idle: 100, ioWait: 50},
		},
		"the sum, not one CPU's line": {
			stat: "cpu0 9 9 9 9 9 9 9 9\ncpu  1 0 0 7 0 0 0 0\n",
			want: cpuTimes{busy: 1, idle: 7},
		},
		"no cpu line":            {stat: "intr 1 2 3\n", wantErr: true},
		"empty":                  {stat: "", wantErr: true},
		"a kernel without steal": {stat: "cpu  1 2 3 4 5 6 7\n", wantErr: true},
		"not a number":           {stat: "cpu  1 2 3 x 5 6 7 8\n", wantErr: true},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := parseCPUTimes(strings.NewReader(tt.stat))

			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestCPUTimes_PercentSince(t *testing.T) {
	first := cpuTimes{busy: 1000, idle: 1000, ioWait: 1000}
	tests := map[string]struct {
		now  cpuTimes
		want int64
	}{
		"all busy":                       {now: cpuTimes{busy: 1200, idle: 1000, ioWait: 1000}, want: 100},
		"all idle":                       {now: cpuTimes{busy: 1000, idle: 1200, ioWait: 1000}, want: 0},
		"waiting for I/O is not busy":    {now: cpuTimes{busy: 1050, idle: 1000, ioWait: 1050}, want: 50},
		"rounds down":                    {now: cpuTimes{busy: 1749, idle: 1251, ioWait: 1000}, want: 74},
		"no time passed":                 {now: first, want: 0},
		"iowait going back is no time":   {now: cpuTimes{busy: 1080, idle: 1020, ioWait: 900}, want: 80},
		"every counter going back is 0%": {now: cpuTimes{}, want: 0},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.now.percentSince(first))
		})
	}
}

// fakeCPU is a host whose CPU times a test moves on.
type fakeCPU struct {
	times cpuTimes
	err   error
}

func (f *fakeCPU) read() (cpuTimes, error) { return f.times, f.err }

// cpuMonitor is a monitor of a CPU watermark of 75% (refusing from 83%, room
// again at 67%) over a fake host, and a step that ticks it with the host
// percent busy.
func cpuMonitor(t *testing.T) (m *loadMonitor, cpu *fakeCPU, step func(percent uint64, ticks int)) {
	t.Helper()
	m = newLoadMonitor(0, 0, 75)
	m.fullGauge = prometheus.NewGauge(prometheus.GaugeOpts{Name: "test_full"})
	m.cpuGauge = prometheus.NewGauge(prometheus.GaugeOpts{Name: "test_host_cpu_percent"})
	cpu = &fakeCPU{}
	m.readCPU = cpu.read
	at := time.Unix(1_000_000, 0)
	return m, cpu, func(percent uint64, ticks int) {
		for range ticks {
			at = at.Add(loadTick)
			cpu.times.busy += percent
			cpu.times.idle += 100 - percent
			m.tick(at, 0)
		}
	}
}

func TestLoadMonitor_Tick_FullAndRefusingOnCPU(t *testing.T) {
	m, _, step := cpuMonitor(t)
	window := int(loadWindow/loadTick) + 1
	admits := func() bool {
		release, ok := m.reserve()
		if ok {
			release()
		}
		return ok
	}

	step(69, window)
	assert.False(t, m.full.Load(), "below the watermark there is room")
	assert.Equal(t, 69.0, testutil.ToFloat64(m.cpuGauge))

	step(80, window)
	assert.True(t, m.full.Load(), "at the watermark the relay is full")
	assert.True(t, admits(), "below the ceiling it still admits")
	assert.Equal(t, 1.0, testutil.ToFloat64(m.fullGauge))

	step(83, window)
	assert.False(t, admits(), "at the ceiling it refuses")

	step(70, window)
	assert.True(t, admits(), "below the ceiling it admits again")
	assert.True(t, m.full.Load(), "above 90% of the watermark it stays full")

	step(60, window)
	assert.False(t, m.full.Load(), "at 90% or less it has room again")
}

// The share is over the window, so a spike shorter than it refuses nobody.
func TestLoadMonitor_Tick_CPUSpike(t *testing.T) {
	m, _, step := cpuMonitor(t)
	step(50, int(loadWindow/loadTick)+1)

	step(100, 1)

	assert.False(t, m.full.Load(), "(4 * 50% + 100%) / 5 is 60%")
	assert.Equal(t, 60.0, testutil.ToFloat64(m.cpuGauge))
}

// A relay that can no longer tell how busy its host is admits, and judges
// again once it can.
func TestLoadMonitor_Tick_CPUUnreadable(t *testing.T) {
	m, cpu, step := cpuMonitor(t)
	window := int(loadWindow/loadTick) + 1
	step(95, window)
	_, ok := m.reserve()
	require.False(t, ok)

	cpu.err = errors.New("gone")
	step(95, 1)
	_, ok = m.reserve()
	assert.False(t, ok, "one reading missed: it still refuses")
	step(95, window)
	_, ok = m.reserve()
	assert.True(t, ok, "unreadable for a whole window: it admits")
	assert.False(t, m.full.Load())

	cpu.err = nil
	step(95, window)
	_, ok = m.reserve()
	assert.False(t, ok, "readable again: it refuses")
}

func TestLoadMonitor_Tick_NoCPUWatermark(t *testing.T) {
	m := newLoadMonitor(0, 0, 0)

	assert.Nil(t, m.readCPU, "without a watermark nothing is read")
	m.tick(time.Unix(1_000_000, 0), 0)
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
	step(95, int(loadWindow/loadTick)+1)
	rec := httptest.NewRecorder()
	refused := metricSessionsRefused.WithLabelValues(refusalFull)

	delta := counterDelta(t, func() { srv.HandleWebTransport(rec, webSocketUpgrade("/acme/app?jwt=a.b.c")) }, refused)

	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	assert.Empty(t, fake.received())
	assert.Equal(t, 1.0, delta)
}

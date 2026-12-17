package relay

import (
	"context"
	"io"
	"math"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/qumo-dev/gomoqt/moqt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/qumo-dev/qumo/internal/placement"
)

func ptr(v int64) *int64 { return &v }

func TestHeartbeatConfigFromEnv(t *testing.T) {
	const url = "https://cp.example.com/v1/relays/qumo-relay-tk1a-1"
	tests := map[string]struct {
		url, host, region string
		relayAddr         string
		want              placement.Config
		reports           bool
		wantErr           bool
	}{
		"unset: no heartbeat": {relayAddr: ":4433"},
		"a relay": {
			url: url, host: "tk1a-1.relay.example.com", region: "tk1a", relayAddr: "0.0.0.0:4433", reports: true,
			want: placement.Config{URL: url, Host: "tk1a-1.relay.example.com", Region: "tk1a", Port: 4433, Role: "hub"},
		},
		"neither host nor region": {
			url: url, relayAddr: "[::]:443", reports: true,
			want: placement.Config{URL: url, Port: 443, Role: "hub"},
		},
		"no port in RELAY_ADDR":      {url: url, relayAddr: "localhost", wantErr: true},
		"a named port in RELAY_ADDR": {url: url, relayAddr: ":https", wantErr: true},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Setenv(envHeartbeatURL, tt.url)
			t.Setenv(envHeartbeatHost, tt.host)
			t.Setenv(envHeartbeatRegion, tt.region)

			cfg, reports, err := heartbeatConfigFromEnv("hub", tt.relayAddr)

			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.reports, reports)
			assert.Equal(t, tt.want, cfg)
		})
	}
}

// fakeShutdownOrder records whether the relay was shut down when drain ran.
type fakeShutdownOrder struct {
	relay           *fakeServer
	drained         bool
	shutBeforeDrain bool
}

func (f *fakeShutdownOrder) drain() {
	f.drained = true
	select {
	case <-f.relay.shutDown():
		f.shutBeforeDrain = true
	default:
	}
}

// drainFirst reports draining before the relay it wraps shuts down (and
// sends its sessions GOAWAY).
func TestDrainFirst_Shutdown(t *testing.T) {
	order := &fakeShutdownOrder{relay: &fakeServer{}}
	d := drainFirst{server: order.relay, drain: order.drain}

	require.NoError(t, d.Shutdown(context.Background()))

	assert.True(t, order.drained)
	assert.False(t, order.shutBeforeDrain, "draining is reported before the relay shuts down")
	select {
	case <-order.relay.shutDown():
	default:
		assert.Fail(t, "the relay was not shut down")
	}
}

func TestSumSamples(t *testing.T) {
	sessions := prometheus.NewCounterVec(prometheus.CounterOpts{Name: "test_sessions_total"}, []string{"transport", "class"})
	sessions.WithLabelValues("quic", "client").Add(3)
	sessions.WithLabelValues("websocket", "client").Add(2)
	sessions.WithLabelValues("quic", "peer").Add(5)
	tests := map[string]struct {
		want []string
		sum  float64
	}{
		"every sample":          {sum: 10},
		"one label":             {want: []string{"class", "client"}, sum: 5},
		"two labels":            {want: []string{"class", "client", "transport", "websocket"}, sum: 2},
		"a value no sample has": {want: []string{"class", "edge"}, sum: 0},
		"a label no sample has": {want: []string{"reason", "dropped"}, sum: 0},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			sum, err := sumSamples(sessions, tt.want...)

			require.NoError(t, err)
			assert.Equal(t, tt.sum, sum)
		})
	}
}

// A gauge that is not known (NaN) is left out; one that is, scaled and
// rounded.
func TestMeasured(t *testing.T) {
	tests := map[string]struct {
		value float64
		want  *int64
	}{
		"unknown":  {value: math.NaN()},
		"negative": {value: -0.01},
		"infinite": {value: math.Inf(1)},
		"zero":     {value: 0, want: ptr(0)},
		"rounded":  {value: 0.0425, want: ptr(43)},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			g := prometheus.NewGauge(prometheus.GaugeOpts{Name: "test_rtt_p95_seconds"})
			g.Set(tt.value)

			assert.Equal(t, tt.want, measured(g, 1000))
		})
	}
}

// A count below zero (a gauge that went past it) is 0; one that can't be
// read is left out.
func TestCount(t *testing.T) {
	tests := map[string]struct {
		value float64
		err   error
		want  *int64
	}{
		"a count":      {value: 7, want: ptr(7)},
		"below zero":   {value: -2, want: ptr(0)},
		"rounded":      {value: 2.5, want: ptr(3)},
		"unreadable":   {value: 7, err: io.ErrUnexpectedEOF},
		"too large":    {value: math.MaxFloat64},
		"not a number": {value: math.NaN()},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tt.want, count(tt.value, tt.err))
		})
	}
}

// The load monitor's last tick is what the heartbeat reports: whether the
// relay is full, its readings while known, its watermarks, and the line's
// counter while it can be read.
func TestLoadMonitor_Reading(t *testing.T) {
	m, line := testMonitor(t, 1000, 0, 0)
	line.iface = "eth0"
	assert.Equal(t, loadReading{maxEgressKbps: 1000}, m.reading(), "before the first tick, nothing is known")

	at := time.Unix(1_000_000, 0)
	m.tick(at)
	lineTicks(t, m, line, &at, 2000, int(loadWindow/loadTick))
	r := m.reading()

	assert.True(t, r.full)
	assert.True(t, r.egressKnown)
	assert.Equal(t, int64(2000), r.egressKbps)
	assert.False(t, r.cpuKnown, "no CPU watermark: not measured")
	assert.False(t, r.memoryKnown, "no memory watermark: not measured")
	assert.Equal(t, int64(1000), r.maxEgressKbps)
	assert.Zero(t, r.maxCPUPercent)
	assert.True(t, r.lineSentKnown)
	assert.Equal(t, line.sentBytes, r.lineSent)

	line.lineErr = io.ErrUnexpectedEOF
	lineTicks(t, m, line, &at, 0, 1)
	assert.False(t, m.reading().lineSentKnown, "a counter that can't be read now is not reported")
}

// The relay's heartbeat load carries its watermarks and leaves out what it
// does not measure.
func TestServer_HeartbeatLoad(t *testing.T) {
	s := &Server{MOQServer: &moqt.Server{}, Config: &Config{MaxEgressKbps: 80000, MaxMemoryPercent: 80}}
	t.Cleanup(func() { assert.NoError(t, s.Close()) })

	l := s.heartbeatLoad()

	assert.False(t, l.Full)
	assert.Equal(t, ptr(80000), l.MaxEgressKbps)
	assert.Nil(t, l.MaxCPUPercent)
	assert.Equal(t, ptr(80), l.MaxMemoryPercent)
	assert.Nil(t, l.CPUPercent, "no CPU watermark: not measured")
	assert.NotNil(t, l.Sessions)
	assert.NotNil(t, l.SessionsRefused)
	assert.NotNil(t, l.MediaEgressBytes)
}

// With auth on, the relay is unavailable while its key set can't admit a
// new session, and available again once it can; with auth off a running
// relay is always available.
func TestHeartbeatLoadFunc_Unavailable(t *testing.T) {
	s := &Server{MOQServer: &moqt.Server{}, Config: &Config{}}
	t.Cleanup(func() { assert.NoError(t, s.Close()) })
	keys := &fakeKeyFreshness{}
	load := heartbeatLoadFunc(s, keys)

	assert.True(t, load().Unavailable, "no fresh key set: it admits no one")
	keys.admits = true
	assert.False(t, load().Unavailable, "a fresh key set: it admits")
	keys.admits = false
	assert.True(t, load().Unavailable, "the key set went stale")

	assert.False(t, heartbeatLoadFunc(s, nil)().Unavailable, "auth off: running is enough")
}

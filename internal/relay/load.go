package relay

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/qumo-dev/qumo/internal/hostcpu"
	"github.com/qumo-dev/qumo/internal/hostnet"
	"github.com/qumo-dev/qumo/internal/watermark"
)

// errFull refuses a client session while the relay is at its ceiling: it is
// unavailable here, and the client tries its next relay.
var errFull = errors.New("relay: at capacity")

// errShare refuses a client session while the relay is full and its tenant
// holds its share (loadMonitor.reserve, loadMonitor.retenant). To the
// client it is errFull: it tries its next relay.
var errShare = fmt.Errorf("%w: its tenant holds its share", errFull)

const (
	// loadTick is how often the relay measures its line, its host's CPU and
	// its memory, and judges whether it is full.
	loadTick = 2 * time.Second
	// loadWindow is the span the egress rate and the CPU share are measured
	// over: both jump from one second to the next (egress.go, cpu.go).
	// Memory is a level, read as it is at each tick. A missed reading of any
	// of them leaves the last value standing for up to a window.
	loadWindow = 10 * time.Second
	// fullRetryAfter is the Retry-After a refused WebTransport client gets:
	// about when the relay may have room again. A client with another relay
	// to try does not wait for it.
	fullRetryAfter = 15 * time.Second
)

// limit is one resource's watermark: the relay is full from max until it is
// back down to 90% of it, and refuses new client sessions from its ceiling,
// 10% above max. Zero max is no limit.
type limit struct {
	max  int64
	full bool
}

// watermark is where the resource is full.
func (l limit) watermark() int64 {
	return l.max
}

// ceiling is where new client sessions are refused (watermark.Ceiling).
func (l limit) ceiling() int64 {
	return watermark.Ceiling(l.max)
}

// judge updates whether the resource is full at value: full from max, room
// again only at or below 90% of it, so that a value hovering at max does not
// make the relay full and not full on every tick.
func (l *limit) judge(value int64) {
	switch {
	case l.max <= 0:
		l.full = false
	case value >= l.max:
		l.full = true
	case value <= watermark.Room(l.max):
		l.full = false
	}
}

// refuses reports whether value is at or above the ceiling.
func (l limit) refuses(value int64) bool {
	return l.max > 0 && value >= l.ceiling()
}

// loadMonitor is what the relay knows of its own load: the rate its host
// sends at on its line, how busy its host's CPU is and how much of its
// memory limit it uses, against their watermarks (Config.MaxEgressKbps,
// Config.MaxCPUPercent, Config.MaxMemoryPercent). It decides whether the
// relay is full, exported as qumo_relay_full for a control plane to read
// (qumo-deploy's heartbeat reports it, and its placement then offers the
// relay last), and whether a new client session is refused. A relay peer is
// never refused: peering carries what clients elsewhere watch.
//
// Every watermark is a resource measured, never a count of sessions: what a
// session costs depends on what it carries, and the resource that runs out
// is what decides. Egress is the line's own counter (internal/hostnet), so
// headers, resends and peers count as they fill it; a hub busy feeding its
// edges takes no more clients, which then go to the edges, which is what its
// lower watermark is for. CPU counts the whole host for the same reason:
// whatever makes it busy, the relay's viewers wait.
type loadMonitor struct {
	// shareMu guards tenants and places, and makes judging a session's share
	// and counting it one step, so a burst of one tenant's connects can't
	// all pass its share before any is counted.
	shareMu sync.Mutex
	// tenants is the client sessions each tenant holds (tenantOf; "" for a
	// session with no tenant yet): who holds the relay while it is full
	// (reserve).
	tenants map[string]int64
	// places is the tenant each admitted session is counted under, by
	// session id, so that an anonymous session's place moves to its tenant
	// once its first ticket names it (retenant).
	places map[string]string
	// refusing is set while a resource is at its ceiling, as of the last
	// tick.
	refusing atomic.Bool
	// full is set while any resource is full.
	full atomic.Bool

	// fullGauge, egressGauge, cpuGauge and memoryGauge are where tick exports
	// what it judged: qumo_relay_full, qumo_relay_egress_kbps,
	// qumo_relay_host_cpu_percent and qumo_relay_memory_percent.
	fullGauge   prometheus.Gauge
	egressGauge prometheus.Gauge
	cpuGauge    prometheus.Gauge
	memoryGauge prometheus.Gauge

	mu     sync.Mutex // guards the fields below: tick's
	egress limit
	cpu    limit
	memory limit
	// egressMeter measures the line (internal/hostnet), with or without an
	// egress watermark: qumo_relay_egress_kbps reports it either way.
	egressMeter *egressMeter
	// cpuMeter measures the host's CPU; nil without a CPU watermark.
	cpuMeter *cpuMeter
	// memoryMeter reads the relay's memory against its limit
	// (internal/hostmem); nil without a memory watermark.
	memoryMeter *memoryMeter
	// last is what the last tick measured and judged (reading).
	last loadReading
}

// loadReading is what a tick measured and judged: what the placement
// heartbeat reports of the relay's load (heartbeat.go). A figure not known
// is reported as nothing.
type loadReading struct {
	full bool
	// egressKbps, cpuPercent and memoryPercent are the readings the
	// watermarks are judged by, each with whether it is known.
	egressKbps, cpuPercent, memoryPercent int64
	egressKnown, cpuKnown, memoryKnown    bool
	// lineSent is the bytes the host has sent on its line, as last read,
	// while the last read succeeded.
	lineSent      uint64
	lineSentKnown bool
	// maxEgressKbps, maxCPUPercent and maxMemoryPercent are the
	// watermarks, 0 for one unset.
	maxEgressKbps, maxCPUPercent, maxMemoryPercent int64
}

// reading is what the last tick measured and judged; before the first, the
// relay is not full and nothing is known.
func (m *loadMonitor) reading() loadReading {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.last
	r.maxEgressKbps, r.maxCPUPercent, r.maxMemoryPercent = m.egress.max, m.cpu.max, m.memory.max
	return r
}

func newLoadMonitor(maxEgressKbps, maxCPUPercent, maxMemoryPercent int64) *loadMonitor {
	m := &loadMonitor{
		egress:      limit{max: maxEgressKbps},
		cpu:         limit{max: maxCPUPercent},
		memory:      limit{max: maxMemoryPercent},
		fullGauge:   metricLoadFull,
		egressGauge: metricLoadEgressKbps,
		cpuGauge:    metricLoadHostCPUPercent,
		memoryGauge: metricLoadMemoryPercent,
		egressMeter: &egressMeter{read: hostnet.Read},
		tenants:     make(map[string]int64),
		places:      make(map[string]string),
	}
	if m.cpu.max > 0 {
		m.cpuMeter = &cpuMeter{read: hostcpu.Read}
	}
	if m.memory.max > 0 {
		m.memoryMeter = &memoryMeter{read: readMemory}
	}
	return m
}

// exportWatermarks sets a series of g to each watermark m has, under the
// name its reading is exported by; an unset one gets none, as 0 would read
// as a relay with no room.
func (m *loadMonitor) exportWatermarks(g *prometheus.GaugeVec) {
	for _, w := range []struct {
		resource string
		max      int64
	}{
		{"egress_kbps", m.egress.max},
		{"host_cpu_percent", m.cpu.max},
		{"memory_percent", m.memory.max},
	} {
		if w.max > 0 {
			g.WithLabelValues(w.resource).Set(float64(w.max))
		}
	}
}

// atCeiling reports whether a resource is at its ceiling, as of the last
// tick: every new client session is refused, before its credential is
// checked.
func (m *loadMonitor) atCeiling() bool {
	return m != nil && m.refusing.Load()
}

// reserve takes a place for client session id of tenant, and reports why it
// got none: errFull while a resource is at its ceiling, errShare while the
// relay is full and tenant already holds its share. release gives the place
// back, once, from whichever tenant it is counted under by then; the caller
// calls it when the session ends.
//
// A full relay is shared, not capped: below the ceiling it admits a tenant
// that holds less than an equal share of its client sessions (the tenants
// holding any, the new one counted), and refuses one that holds that much
// or more, so the tenant holding the most is refused first and a newcomer
// still gets in. A tenant alone may take the whole relay. There is no
// share while the relay has room: shares matter only when there is not
// enough for everyone. A session with no tenant yet ("", one that connected
// without a credential) is not judged here: it names its tenant only with
// its first ticket, which is judged then and moves its place to that
// tenant (retenant). Judging them together here would make every
// customer's not-yet-identified viewers one tenant, the one refused first.
func (m *loadMonitor) reserve(id, tenant string) (release func(), err error) {
	if m == nil {
		return func() {}, nil
	}
	if m.refusing.Load() {
		return nil, errFull
	}
	m.shareMu.Lock()
	defer m.shareMu.Unlock()
	if err := m.judgeShareLocked(tenant); err != nil {
		return nil, err
	}
	m.tenants[tenant]++
	m.places[id] = tenant
	var once sync.Once
	return func() {
		once.Do(func() {
			m.shareMu.Lock()
			defer m.shareMu.Unlock()
			m.leave(m.places[id])
			delete(m.places, id)
		})
	}, nil
}

// judgeShareLocked reports errShare when the relay is full and tenant holds
// its share. m.shareMu is held.
func (m *loadMonitor) judgeShareLocked(tenant string) error {
	if tenant != "" && m.full.Load() && !m.withinShare(tenant) {
		return errShare
	}
	return nil
}

// clients is the client sessions holding a place.
func (m *loadMonitor) clients() int {
	m.shareMu.Lock()
	defer m.shareMu.Unlock()
	return len(m.places)
}

// retenant judges the first ticket of session id, which connected without a
// credential, by its tenant's share, as reserve judges a session that
// connected with one, and if it is admitted counts its place under tenant
// from now on. Judging and moving are one step, so a burst of one tenant's
// first tickets can't all pass its share before any is counted.
func (m *loadMonitor) retenant(id, tenant string) error {
	if m == nil {
		return nil
	}
	m.shareMu.Lock()
	defer m.shareMu.Unlock()
	old, ok := m.places[id]
	if !ok {
		return nil
	}
	if err := m.judgeShareLocked(tenant); err != nil {
		return err
	}
	m.leave(old)
	m.tenants[tenant]++
	m.places[id] = tenant
	return nil
}

// leave takes one session from tenant's count. m.shareMu is held.
func (m *loadMonitor) leave(tenant string) {
	if m.tenants[tenant]--; m.tenants[tenant] <= 0 {
		delete(m.tenants, tenant)
	}
}

// withinShare reports whether tenant holds less than an equal share of the
// client sessions its fellow tenants hold: their total over the tenants
// holding any, tenant counted among them, rounded up. Sessions with no
// tenant yet are left out of both: they are not judged, and counting them
// would only shrink every tenant's share. m.shareMu is held.
func (m *loadMonitor) withinShare(tenant string) bool {
	held, holds := m.tenants[tenant]
	unknown, anyUnknown := m.tenants[""]
	n := int64(len(m.tenants))
	if anyUnknown {
		n--
	}
	if !holds {
		n++
	}
	if n <= 1 {
		return true
	}
	total := int64(len(m.places)) - unknown
	share := (total + n - 1) / n
	return held < share
}

// run measures and judges every loadTick until ctx is done.
func (m *loadMonitor) run(ctx context.Context) {
	if m == nil {
		return
	}
	ticker := time.NewTicker(loadTick)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			m.tick(now)
		}
	}
}

// tick measures the line, the CPU and the memory at now, and judges the
// relay from them. A missed reading leaves the last value standing (the
// meters), so one failed read does not let a burst in; a resource with no
// reading for a whole window is unknown: it neither makes the relay full nor
// refuses, since refusing everyone on a reading nobody took would be worse.
func (m *loadMonitor) tick(now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()

	kbps, egressKnown := m.egressMeter.measure(now)
	var cpuPercent, memoryPercent int64
	var cpuKnown, memoryKnown bool
	if m.cpuMeter != nil {
		cpuPercent, cpuKnown = m.cpuMeter.measure(now)
	}
	if m.memoryMeter != nil {
		memoryPercent, memoryKnown = m.memoryMeter.measure(now)
	}

	m.egress.judge(kbps)
	m.cpu.judge(cpuPercent)
	m.memory.judge(memoryPercent)
	full := m.egress.full || m.cpu.full || m.memory.full
	refusing := m.egress.refuses(kbps) || m.cpu.refuses(cpuPercent) || m.memory.refuses(memoryPercent)
	readings := []watermarkReading{
		{name: "egress_kbps", limit: m.egress, value: kbps},
		{name: "host_cpu_percent", limit: m.cpu, value: cpuPercent},
		{name: "memory_percent", limit: m.memory, value: memoryPercent},
	}
	if m.full.Swap(full) != full {
		attrs := append([]any{"full", full, "client_sessions", m.clients()}, watermarkAttrs(readings, "max", limit.watermark)...)
		slog.Info("relay: load: full changed", attrs...)
	}
	if m.refusing.Swap(refusing) != refusing {
		attrs := append([]any{"refusing", refusing}, watermarkAttrs(readings, "ceiling", limit.ceiling)...)
		slog.Info("relay: load: refusing new client sessions changed", attrs...)
	}
	sent, sentKnown := m.egressMeter.sent()
	m.last = loadReading{
		full:       full,
		egressKbps: kbps, cpuPercent: cpuPercent, memoryPercent: memoryPercent,
		egressKnown: egressKnown, cpuKnown: cpuKnown, memoryKnown: memoryKnown,
		lineSent: sent, lineSentKnown: sentKnown,
	}
	m.fullGauge.Set(boolGauge(full))
	m.egressGauge.Set(knownGauge(kbps, egressKnown))
	m.cpuGauge.Set(knownGauge(cpuPercent, cpuKnown))
	m.memoryGauge.Set(knownGauge(memoryPercent, memoryKnown))
}

// watermarkReading is a resource's value at a tick against its watermark,
// for the log lines tick writes when the relay's state changes.
type watermarkReading struct {
	name  string
	limit limit
	value int64
}

// watermarkAttrs is each set watermark's value and its bound, the bound
// named name_kind (max_egress_kbps, ceiling_memory_percent): unset ones are
// left out, since a bound of 0 would read as one reached at once.
func watermarkAttrs(readings []watermarkReading, kind string, bound func(limit) int64) []any {
	var attrs []any
	for _, r := range readings {
		if r.limit.max > 0 {
			attrs = append(attrs, r.name, r.value, kind+"_"+r.name, bound(r.limit))
		}
	}
	return attrs
}

// retryAfter is d as a Retry-After value: whole seconds, rounded up.
func retryAfter(d time.Duration) string {
	return strconv.FormatInt(int64((d+time.Second-1)/time.Second), 10)
}

func boolGauge(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

// knownGauge is v as a gauge value, NaN while it is not known.
func knownGauge(v int64, known bool) float64 {
	if !known {
		return math.NaN()
	}
	return float64(v)
}

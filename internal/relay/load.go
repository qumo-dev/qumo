package relay

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"runtime/metrics"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/qumo-dev/qumo/internal/hostcpu"
	"github.com/qumo-dev/qumo/internal/hostmem"
	"github.com/qumo-dev/qumo/internal/hostnet"
	"github.com/qumo-dev/qumo/internal/watermark"
)

// errFull refuses a client session while the relay is at its ceiling: it is
// unavailable here, and the client tries its next relay (load.go).
var errFull = errors.New("relay: at capacity")

// errShare refuses a client session while the relay is full and its tenant
// holds its share (loadMonitor.reserve). To the client it is errFull: it
// tries its next relay.
var errShare = fmt.Errorf("%w: its tenant holds its share", errFull)

const (
	// loadTick is how often the relay measures its line, its host's CPU and
	// its memory, and judges whether it is full.
	loadTick = 2 * time.Second
	// loadWindow is the span the egress rate and the CPU share are measured
	// over: both jump from one second to the next (cpu.go). Memory is a
	// level, read as it is at each tick.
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

// egressSample is the line's sent-byte total at a time.
type egressSample struct {
	at    time.Time
	bytes int64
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
	// clients is the client sessions admitted and not yet ended, what the
	// relay reports it holds.
	clients atomic.Int64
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
	// egressKbps is the line's rate over the last loadWindow.
	egressKbps atomic.Int64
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

	mu      sync.Mutex // guards the fields below: tick's
	egress  limit
	cpu     limit
	memory  limit
	samples []egressSample
	// readLine reads the line's sent bytes (internal/hostnet).
	readLine func() (uint64, error)
	// cpuMeter measures the host's CPU; nil without a CPU watermark.
	cpuMeter *cpuMeter
	// readMemory reads the relay's memory against its limit
	// (internal/hostmem); nil without a memory watermark.
	readMemory func() (hostmem.Usage, error)
}

func newLoadMonitor(maxEgressKbps, maxCPUPercent, maxMemoryPercent int64) *loadMonitor {
	m := &loadMonitor{
		egress:      limit{max: max(maxEgressKbps, 0)},
		cpu:         limit{max: max(maxCPUPercent, 0)},
		memory:      limit{max: max(maxMemoryPercent, 0)},
		fullGauge:   metricLoadFull,
		egressGauge: metricLoadEgressKbps,
		cpuGauge:    metricLoadHostCPUPercent,
		memoryGauge: metricLoadMemoryPercent,
		readLine:    readLine,
		tenants:     make(map[string]int64),
		places:      make(map[string]string),
	}
	if m.cpu.max > 0 {
		m.cpuMeter = &cpuMeter{read: hostcpu.Read}
	}
	if m.memory.max > 0 {
		m.readMemory = func() (hostmem.Usage, error) { return readMemory(hostmem.Read, heapFreeBytes) }
	}
	return m
}

// heapFreeMetric is the Go heap the runtime holds free and has not yet given
// back to the system: it returns it gradually, over minutes, and reuses it
// for new allocations meanwhile.
const heapFreeMetric = "/memory/classes/heap/free:bytes"

// readMemory is the relay's memory against its limit (read), less the heap
// its runtime holds free (heapFree). The cgroup counts that heap as used
// until the runtime returns it, so after a spike the relay would read as
// nearly full while idle; new sessions reuse it rather than grow the
// total, so it is room. What is left is what the relay holds, kernel
// memory such as its sockets' buffers included: what the kernel kills on.
func readMemory(read func() (hostmem.Usage, error), heapFree func() uint64) (hostmem.Usage, error) {
	u, err := read()
	if err != nil {
		return hostmem.Usage{}, err
	}
	u.Used -= min(heapFree(), u.Used)
	return u, nil
}

// heapFreeBytes reads heapFreeMetric from the runtime.
func heapFreeBytes() uint64 {
	s := []metrics.Sample{{Name: heapFreeMetric}}
	metrics.Read(s)
	if s[0].Value.Kind() != metrics.KindUint64 {
		return 0
	}
	return s[0].Value.Uint64()
}

// readLine is the bytes the host has sent on its line.
func readLine() (uint64, error) {
	sent, _, err := hostnet.Read()
	return sent, err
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
// without a credential) is not judged: it may name its tenant only with a
// ticket after it connects (retenant), and the relay bounds such sessions
// already (Server.MaxPendingAnonymous, Server.AuthDeadline). Judging them
// together would make every customer's not-yet-identified viewers one
// tenant, the one refused first.
func (m *loadMonitor) reserve(id, tenant string) (release func(), err error) {
	if m == nil {
		return func() {}, nil
	}
	if m.refusing.Load() {
		return nil, errFull
	}
	m.shareMu.Lock()
	defer m.shareMu.Unlock()
	if tenant != "" && m.full.Load() && !m.withinShare(tenant) {
		return nil, errShare
	}
	m.tenants[tenant]++
	m.places[id] = tenant
	m.clients.Add(1)
	var once sync.Once
	return func() {
		once.Do(func() {
			m.shareMu.Lock()
			defer m.shareMu.Unlock()
			m.leave(m.places[id])
			delete(m.places, id)
			m.clients.Add(-1)
		})
	}, nil
}

// retenant counts session id's place under tenant from now on: an anonymous
// session's, once its first ticket named its tenant. It refuses nothing: the
// session is open, and the share judges the sessions that come after it.
func (m *loadMonitor) retenant(id, tenant string) {
	if m == nil {
		return
	}
	m.shareMu.Lock()
	defer m.shareMu.Unlock()
	old, ok := m.places[id]
	if !ok || old == tenant {
		return
	}
	m.leave(old)
	m.tenants[tenant]++
	m.places[id] = tenant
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
	total := m.clients.Load() - unknown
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
// relay from them. A resource it can't measure is unknown: it neither makes
// the relay full nor refuses, since refusing everyone on a reading nobody
// took would be worse.
func (m *loadMonitor) tick(now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()

	kbps, egressKnown := m.measureEgress(now)
	m.egressKbps.Store(kbps)
	var cpuPercent int64
	cpuKnown := false
	if m.cpuMeter != nil {
		cpuPercent, cpuKnown = m.cpuMeter.measure(now)
	}
	memoryPercent, memoryKnown := m.measureMemory()

	m.egress.judge(kbps)
	m.cpu.judge(cpuPercent)
	m.memory.judge(memoryPercent)
	full := m.egress.full || m.cpu.full || m.memory.full
	refusing := m.egress.refuses(kbps) || m.cpu.refuses(cpuPercent) || m.memory.refuses(memoryPercent)
	if m.full.Swap(full) != full {
		slog.Info("relay: load: full changed", "full", full,
			"client_sessions", m.clients.Load(),
			"egress_kbps", kbps, "max_egress_kbps", m.egress.max,
			"host_cpu_percent", cpuPercent, "max_cpu_percent", m.cpu.max,
			"memory_percent", memoryPercent, "max_memory_percent", m.memory.max)
	}
	if m.refusing.Swap(refusing) != refusing {
		slog.Info("relay: load: refusing new client sessions changed", "refusing", refusing,
			"egress_kbps", kbps, "egress_ceiling_kbps", m.egress.ceiling(),
			"host_cpu_percent", cpuPercent, "cpu_ceiling_percent", m.cpu.ceiling(),
			"memory_percent", memoryPercent, "memory_ceiling_percent", m.memory.ceiling())
	}
	m.fullGauge.Set(boolGauge(full))
	m.egressGauge.Set(knownGauge(kbps, egressKnown))
	m.cpuGauge.Set(knownGauge(cpuPercent, cpuKnown))
	m.memoryGauge.Set(knownGauge(memoryPercent, memoryKnown))
}

// measureEgress reads the line at now and returns its rate over the window,
// in kbit/s, and whether it is known. A failed reading forgets the window:
// a rate across a gap would be a guess.
func (m *loadMonitor) measureEgress(now time.Time) (kbps int64, known bool) {
	sent, err := m.readLine()
	if err != nil {
		m.samples = nil
		return 0, false
	}
	m.samples = append(m.samples, egressSample{at: now, bytes: int64(sent)})
	// Keep the newest sample at or before the window's start, so the rate
	// spans the whole window once there is one.
	start := 0
	for start+1 < len(m.samples) && now.Sub(m.samples[start+1].at) >= loadWindow {
		start++
	}
	m.samples = m.samples[start:]
	first := m.samples[0]
	elapsed := now.Sub(first.at)
	if len(m.samples) < 2 || elapsed <= 0 {
		return 0, false
	}
	// A counter that went back (an interface reset) counts as still.
	return max(int64(sent)-first.bytes, 0) * 8 * int64(time.Millisecond) / int64(elapsed), true
}

// measureMemory is the share of its memory limit the relay uses, and
// whether it is known.
func (m *loadMonitor) measureMemory() (percent int64, known bool) {
	if m.readMemory == nil {
		return 0, false
	}
	u, err := m.readMemory()
	if err != nil {
		return 0, false
	}
	return u.Percent(), true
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

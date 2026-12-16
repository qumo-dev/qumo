package relay

import (
	"log/slog"
	"runtime/metrics"
	"time"

	"github.com/qumo-dev/qumo/internal/hostmem"
)

// memoryMeter reads the share of its memory limit the relay uses. Memory is
// a level, read as it is at each tick; a missed reading leaves the last share
// standing, and a whole window without one makes it unknown.
type memoryMeter struct {
	read func() (hostmem.Usage, error)
	// percent is the last share read, at at, while known.
	percent int64
	at      time.Time
	known   bool
	// failing is set while the memory can't be read.
	failing bool
}

// measure reads the memory at now and returns the share in use, in percent,
// and whether it is known.
func (m *memoryMeter) measure(now time.Time) (percent int64, known bool) {
	u, err := m.read()
	if err == nil {
		m.percent, m.at, m.known = u.Percent(), now, true
	}
	if failing := err != nil; failing != m.failing {
		m.failing = failing
		if failing {
			slog.Warn("relay: load: the relay's memory can't be read; the memory watermark is off until it can", "err", err)
		} else {
			slog.Info("relay: load: the relay's memory can be read again")
		}
	}
	if err != nil && m.known && now.Sub(m.at) >= loadWindow {
		m.percent, m.known = 0, false
	}
	return m.percent, m.known
}

// heapFreeMetric is the Go heap the runtime holds free and has not yet given
// back to the system: it returns it gradually, over minutes, and reuses it
// for new allocations meanwhile.
const heapFreeMetric = "/memory/classes/heap/free:bytes"

// readMemory is the relay's memory against its limit, less the heap its
// runtime holds free (lessHeapFree).
func readMemory() (hostmem.Usage, error) {
	u, err := hostmem.Read()
	if err != nil {
		return hostmem.Usage{}, err
	}
	return lessHeapFree(u, heapFreeBytes()), nil
}

// lessHeapFree is u less heapFree, the heap the runtime holds free. The
// cgroup counts that heap as used until the runtime returns it, so after a
// spike the relay would read as nearly full while idle; new sessions reuse
// it rather than grow the total, so it is room. What is left is what the
// relay holds, kernel memory such as its sockets' buffers included: what the
// kernel kills on.
func lessHeapFree(u hostmem.Usage, heapFree uint64) hostmem.Usage {
	u.Used -= min(heapFree, u.Used)
	return u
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

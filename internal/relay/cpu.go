package relay

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
)

// procStat is where Linux reports the host's CPU times.
const procStat = "/proc/stat"

// cpuTimes is the host's cumulative CPU times, in clock ticks summed over
// its CPUs. Busy counts the time a hypervisor gave to other guests (steal)
// with the time spent working: neither is there for this relay to use.
type cpuTimes struct {
	busy, idle, ioWait uint64
}

// readCPUTimes reads the host's CPU times. It fails where there is no
// /proc/stat, which is every system but Linux.
func readCPUTimes() (times cpuTimes, err error) {
	f, err := os.Open(procStat)
	if err != nil {
		return cpuTimes{}, fmt.Errorf("read CPU times: %w", err)
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	return parseCPUTimes(f)
}

// parseCPUTimes reads the line of r, in /proc/stat's format, that sums the
// host's CPUs.
func parseCPUTimes(r io.Reader) (cpuTimes, error) {
	// user nice system idle iowait irq softirq steal. Guest time, which
	// follows, is already in user.
	const want = 8
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) == 0 || fields[0] != "cpu" {
			continue
		}
		if len(fields) < 1+want {
			return cpuTimes{}, fmt.Errorf("read CPU times: %d fields, want at least %d", len(fields)-1, want)
		}
		var v [want]uint64
		for i := range v {
			n, err := strconv.ParseUint(fields[1+i], 10, 64)
			if err != nil {
				return cpuTimes{}, fmt.Errorf("read CPU times: %w", err)
			}
			v[i] = n
		}
		return cpuTimes{busy: v[0] + v[1] + v[2] + v[5] + v[6] + v[7], idle: v[3], ioWait: v[4]}, nil
	}
	if err := scanner.Err(); err != nil {
		return cpuTimes{}, fmt.Errorf("read CPU times: %w", err)
	}
	return cpuTimes{}, errors.New("read CPU times: no cpu line")
}

// percentSince is the share of the host's CPU time that was busy since
// first, in percent rounded down, and 0 when no time passed.
func (t cpuTimes) percentSince(first cpuTimes) int64 {
	busy := ticksSince(t.busy, first.busy)
	total := busy + ticksSince(t.idle, first.idle) + ticksSince(t.ioWait, first.ioWait)
	if total == 0 {
		return 0
	}
	return int64(100 * float64(busy) / float64(total))
}

// ticksSince is now - first, or 0 when the counter went back, as the
// kernel's iowait can.
func ticksSince(now, first uint64) uint64 {
	if now < first {
		return 0
	}
	return now - first
}

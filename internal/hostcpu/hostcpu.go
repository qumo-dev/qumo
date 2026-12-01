// Package hostcpu reads how busy the host's CPU is, for the relay's CPU
// watermark (internal/relay) and for `qumo doctor`, which says whether a
// relay can keep one here. Linux only.
package hostcpu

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

// The fields of Times that are not busy. The others (user, nice, system, irq,
// softirq, steal) are: the time a hypervisor gave to other guests is no more
// there for this host to use than the time it spent working.
const (
	fieldIdle   = 3
	fieldIOWait = 4
)

// Times is the host's cumulative CPU times, in clock ticks summed over its
// CPUs, in /proc/stat's order: user, nice, system, idle, iowait, irq,
// softirq, steal.
type Times [8]uint64

// Read reads the host's CPU times. It fails where they are not reported
// (every system but Linux) or are all zero, as in a sandbox that does not
// count them.
func Read() (times Times, err error) {
	f, err := os.Open(procStat)
	if err != nil {
		return Times{}, fmt.Errorf("read CPU times: %w", err)
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	return parse(f)
}

// parse reads the line of r, in /proc/stat's format, that sums the host's
// CPUs.
func parse(r io.Reader) (Times, error) {
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) == 0 || fields[0] != "cpu" {
			continue
		}
		// Guest time may follow; it is already in user.
		var t Times
		if len(fields) < 1+len(t) {
			return Times{}, fmt.Errorf("read CPU times: %d fields, want at least %d", len(fields)-1, len(t))
		}
		for i := range t {
			n, err := strconv.ParseUint(fields[1+i], 10, 64)
			if err != nil {
				return Times{}, fmt.Errorf("read CPU times: %w", err)
			}
			t[i] = n
		}
		if t == (Times{}) {
			return Times{}, errors.New("read CPU times: all zero, the host does not count them")
		}
		return t, nil
	}
	if err := scanner.Err(); err != nil {
		return Times{}, fmt.Errorf("read CPU times: %w", err)
	}
	return Times{}, errors.New("read CPU times: no cpu line")
}

// PercentSince is the share of the host's CPU time that was busy since
// first, in percent rounded down, and whether any time passed. A counter that
// went back (iowait can, and steal when a guest moves host) counts as still.
func (t Times) PercentSince(first Times) (percent int64, ok bool) {
	var busy, total uint64
	for i, now := range t {
		if now < first[i] {
			continue
		}
		total += now - first[i]
		if i != fieldIdle && i != fieldIOWait {
			busy += now - first[i]
		}
	}
	if total == 0 {
		return 0, false
	}
	return int64(100 * float64(busy) / float64(total)), true
}

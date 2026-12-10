// Package hostmem reads how much of its memory limit the relay's process
// uses, for the relay's memory watermark (internal/relay) and for `qumo
// doctor`, which says whether a relay can keep one here. Linux only.
//
// The limit is the one the process is killed at: its cgroup's memory.max
// when one is set (Nomad, systemd and containers set it), else the host's
// memory. The use is the cgroup's working set, as the kernel and container
// runtimes judge it: memory.current less the page cache the kernel can
// reclaim (inactive_file), which fills without the relay holding any more.
package hostmem

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path"
	"strconv"
	"strings"
)

// Where Linux reports the process's cgroup and the host's memory.
const (
	procSelfCgroup = "/proc/self/cgroup"
	procMeminfo    = "/proc/meminfo"
	cgroupRoot     = "/sys/fs/cgroup"
)

// Usage is the memory the process uses and the limit it is killed at, in
// bytes.
type Usage struct {
	Used  uint64
	Limit uint64
}

// Percent is Used as a share of Limit, in percent rounded down.
func (u Usage) Percent() int64 {
	if u.Limit == 0 {
		return 0
	}
	return int64(100 * float64(u.Used) / float64(u.Limit))
}

// Read reads the process's memory use against its limit. It fails where
// neither a cgroup v2 nor the host's memory is reported (every system but
// Linux).
func Read() (Usage, error) {
	return read(os.ReadFile)
}

// errNoLimit is a cgroup whose memory.max is "max": the host's memory is
// the limit then.
var errNoLimit = errors.New("the cgroup sets no memory limit")

func read(readFile func(string) ([]byte, error)) (Usage, error) {
	if dir, err := cgroupDir(readFile); err == nil {
		u, err := readCgroup(readFile, dir)
		if err == nil {
			return u, nil
		}
		if !errors.Is(err, errNoLimit) {
			return Usage{}, err
		}
	}
	return readHost(readFile)
}

// cgroupDir is the process's cgroup v2 directory, from its "0::" line.
func cgroupDir(readFile func(string) ([]byte, error)) (string, error) {
	b, err := readFile(procSelfCgroup)
	if err != nil {
		return "", fmt.Errorf("read memory: %w", err)
	}
	for line := range strings.Lines(string(b)) {
		if p, ok := strings.CutPrefix(strings.TrimSpace(line), "0::"); ok {
			return path.Join(cgroupRoot, p), nil
		}
	}
	return "", errors.New("read memory: no cgroup v2 line")
}

func readCgroup(readFile func(string) ([]byte, error), dir string) (Usage, error) {
	maxText, err := readFile(dir + "/memory.max")
	if err != nil {
		return Usage{}, fmt.Errorf("read memory: %w", err)
	}
	if strings.TrimSpace(string(maxText)) == "max" {
		return Usage{}, errNoLimit
	}
	limit, err := parseUint(string(maxText))
	if err != nil {
		return Usage{}, fmt.Errorf("read memory.max: %w", err)
	}
	currentText, err := readFile(dir + "/memory.current")
	if err != nil {
		return Usage{}, fmt.Errorf("read memory: %w", err)
	}
	current, err := parseUint(string(currentText))
	if err != nil {
		return Usage{}, fmt.Errorf("read memory.current: %w", err)
	}
	stat, err := readFile(dir + "/memory.stat")
	if err != nil {
		return Usage{}, fmt.Errorf("read memory: %w", err)
	}
	inactive, err := field(string(stat), "inactive_file")
	if err != nil {
		return Usage{}, fmt.Errorf("read memory.stat: %w", err)
	}
	return Usage{Used: current - min(inactive, current), Limit: limit}, nil
}

// readHost is the host's memory in use against all of it, for a process
// with no cgroup limit.
func readHost(readFile func(string) ([]byte, error)) (Usage, error) {
	b, err := readFile(procMeminfo)
	if err != nil {
		return Usage{}, fmt.Errorf("read memory: %w", err)
	}
	total, err := field(string(b), "MemTotal:")
	if err != nil {
		return Usage{}, fmt.Errorf("read meminfo: %w", err)
	}
	available, err := field(string(b), "MemAvailable:")
	if err != nil {
		return Usage{}, fmt.Errorf("read meminfo: %w", err)
	}
	if total == 0 {
		return Usage{}, errors.New("read meminfo: MemTotal is 0")
	}
	// meminfo counts in kB.
	return Usage{Used: (total - min(available, total)) * 1024, Limit: total * 1024}, nil
}

// field is the number after key at the start of a line of text.
func field(text, key string) (uint64, error) {
	scanner := bufio.NewScanner(strings.NewReader(text))
	for scanner.Scan() {
		f := strings.Fields(scanner.Text())
		if len(f) >= 2 && f[0] == key {
			return parseUint(f[1])
		}
	}
	return 0, fmt.Errorf("no %s", key)
}

func parseUint(s string) (uint64, error) {
	return strconv.ParseUint(strings.TrimSpace(s), 10, 64)
}

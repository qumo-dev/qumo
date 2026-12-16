// Package hostmem reads how much of its memory limit the relay's process
// uses, for the relay's memory watermark (internal/relay) and for `qumo
// doctor`, which says whether a relay can keep one here. Linux only.
//
// The limit is the one the process is killed at: the memory.max of its
// cgroup v2 or of an ancestor's, the one nearest to being reached (Nomad,
// systemd and containers set them), else the host's memory. The use is the
// cgroup's working set, as the kernel and container runtimes judge it:
// memory.current less the page cache the kernel can reclaim
// (inactive_file), which fills without the relay holding any more. Under
// cgroup v1 alone the host's memory is the limit.
package hostmem

import (
	"bufio"
	"errors"
	"fmt"
	"io/fs"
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

func read(readFile func(string) ([]byte, error)) (Usage, error) {
	dir, err := cgroupDir(readFile)
	if err != nil {
		return readHost(readFile)
	}
	var tightest Usage
	limited := false
	// The kernel kills on whichever limit over the process is reached
	// first: take the cgroup nearest to its own. The root is read too: in a
	// container with its own cgroup namespace the process's cgroup reads as
	// the root, and its memory.max is the container's; the host's own root
	// has none.
	for ; dir == cgroupRoot || strings.HasPrefix(dir, cgroupRoot+"/"); dir = path.Dir(dir) {
		u, ok, err := readCgroup(readFile, dir)
		if err != nil {
			return Usage{}, err
		}
		if ok && (!limited || u.Percent() > tightest.Percent()) {
			tightest, limited = u, true
		}
	}
	if !limited {
		return readHost(readFile)
	}
	return tightest, nil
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

// readCgroup is dir's working set against its memory.max, and whether it
// sets one: not when it reads "max", nor when the file is missing (the host's
// root cgroup, or a host that keeps memory under cgroup v1).
func readCgroup(readFile func(string) ([]byte, error), dir string) (Usage, bool, error) {
	maxText, err := readFile(dir + "/memory.max")
	if errors.Is(err, fs.ErrNotExist) {
		return Usage{}, false, nil
	}
	if err != nil {
		return Usage{}, false, fmt.Errorf("read memory: %w", err)
	}
	if strings.TrimSpace(string(maxText)) == "max" {
		return Usage{}, false, nil
	}
	limit, err := parseUint(string(maxText))
	if err != nil {
		return Usage{}, false, fmt.Errorf("read memory.max: %w", err)
	}
	currentText, err := readFile(dir + "/memory.current")
	if err != nil {
		return Usage{}, false, fmt.Errorf("read memory: %w", err)
	}
	current, err := parseUint(string(currentText))
	if err != nil {
		return Usage{}, false, fmt.Errorf("read memory.current: %w", err)
	}
	stat, err := readFile(dir + "/memory.stat")
	if err != nil {
		return Usage{}, false, fmt.Errorf("read memory: %w", err)
	}
	inactive, err := field(string(stat), "inactive_file")
	if err != nil {
		return Usage{}, false, fmt.Errorf("read memory.stat: %w", err)
	}
	return Usage{Used: current - min(inactive, current), Limit: limit}, true, nil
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

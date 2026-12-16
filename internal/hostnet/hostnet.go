// Package hostnet reads the bytes the host has sent on its line, for the
// relay's egress watermark (internal/relay) and for `qumo doctor`, which
// says whether a relay can keep one here. Linux only.
//
// The line is the interface of the host's IPv4 default route (an IPv6-only
// host has none, and can't keep the watermark): what a provider
// caps (Sakura's shared segment, 100 Mbps a server). Its counter is what
// fills, headers, resends, peers and the OS included, so one watermark
// holds for small audio packets and large video ones alike, where counting
// the media the relay writes misses the headers small packets carry.
package hostnet

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// Where Linux reports the routes and each interface's counters.
const (
	procNetRoute = "/proc/net/route"
	procNetDev   = "/proc/net/dev"
)

// Line is the bytes the host has sent on its line, and the interface they
// were counted on: a counter is comparable only with the same interface's.
type Line struct {
	Interface string
	Sent      uint64
}

// Read reads the default route's interface and the bytes it has sent. It
// fails where the routes or counters are not reported (every system but
// Linux) or there is no IPv4 default route.
func Read() (Line, error) {
	return read(os.ReadFile)
}

func read(readFile func(string) ([]byte, error)) (Line, error) {
	routes, err := readFile(procNetRoute)
	if err != nil {
		return Line{}, fmt.Errorf("read the line: %w", err)
	}
	iface, err := defaultInterface(string(routes))
	if err != nil {
		return Line{}, err
	}
	dev, err := readFile(procNetDev)
	if err != nil {
		return Line{}, fmt.Errorf("read the line: %w", err)
	}
	sent, err := transmitted(string(dev), iface)
	if err != nil {
		return Line{}, err
	}
	return Line{Interface: iface, Sent: sent}, nil
}

// defaultInterface is the interface of the route to 00000000 with mask
// 00000000 in /proc/net/route's format, the lowest metric first.
func defaultInterface(routes string) (string, error) {
	best, bestMetric := "", uint64(0)
	scanner := bufio.NewScanner(strings.NewReader(routes))
	for scanner.Scan() {
		// Iface Destination Gateway Flags RefCnt Use Metric Mask ...
		f := strings.Fields(scanner.Text())
		if len(f) < 8 || f[1] != "00000000" || f[7] != "00000000" {
			continue
		}
		metric, err := strconv.ParseUint(f[6], 10, 64)
		if err != nil {
			continue
		}
		if best == "" || metric < bestMetric {
			best, bestMetric = f[0], metric
		}
	}
	if best == "" {
		return "", errors.New("read the line: no IPv4 default route")
	}
	return best, nil
}

// transmitted is iface's transmitted bytes in /proc/net/dev's format: after
// "iface:", eight receive counters, then the transmitted bytes.
func transmitted(dev, iface string) (uint64, error) {
	scanner := bufio.NewScanner(strings.NewReader(dev))
	for scanner.Scan() {
		name, counters, ok := strings.Cut(scanner.Text(), ":")
		if !ok || strings.TrimSpace(name) != iface {
			continue
		}
		f := strings.Fields(counters)
		if len(f) < 9 {
			return 0, fmt.Errorf("read the line: %s has %d counters, want at least 9", iface, len(f))
		}
		n, err := strconv.ParseUint(f[8], 10, 64)
		if err != nil {
			return 0, fmt.Errorf("read the line: %w", err)
		}
		return n, nil
	}
	return 0, fmt.Errorf("read the line: no counters for %s", iface)
}

package relay

import (
	"errors"
	"log/slog"
	"time"

	"github.com/qumo-dev/qumo/internal/hostcpu"
)

// errCPUStill is a reading of the host's CPU times that did not move over a
// whole window.
var errCPUStill = errors.New("the host's CPU times did not move")

// cpuReading is the host's CPU times when they were read.
type cpuReading struct {
	at    time.Time
	times hostcpu.Times
}

// cpuMeter measures how busy the host's CPU is over loadWindow. It keeps real
// readings only, each with its time, so a share never spans time nobody
// measured, and knows a share only once its readings span the window: a relay
// that just started is not judged by the seconds its clients reconnect in.
type cpuMeter struct {
	read     func() (hostcpu.Times, error)
	readings []cpuReading
	// percent is the last share measured, while known.
	percent int64
	known   bool
	// failing is set while the times can't be read.
	failing bool
}

// measure takes a reading at now and returns the busy share over the window,
// in percent, and whether it is known. A missed reading leaves the last share
// standing; a whole window without one makes it unknown.
func (c *cpuMeter) measure(now time.Time) (percent int64, known bool) {
	times, err := c.read()
	if err == nil {
		c.readings = append(c.readings, cpuReading{at: now, times: times})
		// Keep the newest reading at or before the window's start, so the
		// share spans the whole window.
		start := 0
		for start+1 < len(c.readings) && now.Sub(c.readings[start+1].at) >= loadWindow {
			start++
		}
		c.readings = c.readings[start:]
		if first := c.readings[0]; now.Sub(first.at) >= loadWindow {
			p, moved := times.PercentSince(first.times)
			if moved {
				c.percent, c.known = p, true
			} else {
				err = errCPUStill
			}
		}
	}
	if failing := err != nil; failing != c.failing {
		c.failing = failing
		if failing {
			slog.Warn("relay: load: the host's CPU times can't be read; the CPU watermark is off until they can", "err", err)
		} else {
			slog.Info("relay: load: the host's CPU times can be read again")
		}
	}
	if err != nil && (len(c.readings) == 0 || errors.Is(err, errCPUStill) ||
		now.Sub(c.readings[len(c.readings)-1].at) >= loadWindow) {
		c.readings, c.percent, c.known = nil, 0, false
	}
	return c.percent, c.known
}

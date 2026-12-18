package relay

import (
	"log/slog"
	"time"

	"github.com/qumo-dev/qumo/internal/hostnet"
)

// egressReading is the line's counter when it was read.
type egressReading struct {
	at   time.Time
	line hostnet.Line
}

// egressMeter measures the rate the host sends at on its line over
// loadWindow, as cpuMeter measures its CPU: it keeps real readings only,
// each with its time, and knows a rate only once its readings span the
// window, so a burst of a few seconds is not taken for the rate. A counter
// is compared only with the same interface's: when the default route moves
// to another interface, or the counter goes back (a reset), the window
// starts over.
type egressMeter struct {
	read     func() (hostnet.Line, error)
	readings []egressReading
	// kbps is the last rate measured, while known.
	kbps  int64
	known bool
	// failing is set while the line can't be read.
	failing bool
	// sentSince is what the line sent between its last two readings of the
	// same interface, not yet taken (takeSent).
	sentSince uint64
}

// measure takes a reading at now and returns the rate over the window, in
// kbit/s, and whether it is known. A missed reading leaves the last rate
// standing; a whole window without one makes it unknown.
func (e *egressMeter) measure(now time.Time) (kbps int64, known bool) {
	line, err := e.read()
	if err == nil {
		if n := len(e.readings); n > 0 {
			last := e.readings[n-1].line
			if last.Interface != line.Interface || line.Sent < last.Sent {
				e.readings, e.kbps, e.known = nil, 0, false
			} else {
				e.sentSince += line.Sent - last.Sent
			}
		}
		e.readings = append(e.readings, egressReading{at: now, line: line})
		// Keep the newest reading at or before the window's start, so the
		// rate spans the whole window.
		start := 0
		for start+1 < len(e.readings) && now.Sub(e.readings[start+1].at) >= loadWindow {
			start++
		}
		e.readings = e.readings[start:]
		if first := e.readings[0]; now.Sub(first.at) >= loadWindow {
			e.kbps = int64(line.Sent-first.line.Sent) * 8 / now.Sub(first.at).Milliseconds()
			e.known = true
		}
	}
	if failing := err != nil; failing != e.failing {
		e.failing = failing
		if failing {
			slog.Warn("relay: load: the line can't be read; the egress watermark is off until it can", "err", err)
		} else {
			slog.Info("relay: load: the line can be read again")
		}
	}
	if err != nil && (len(e.readings) == 0 || now.Sub(e.readings[len(e.readings)-1].at) >= loadWindow) {
		e.readings, e.kbps, e.known = nil, 0, false
	}
	return e.kbps, e.known
}

// takeSent returns the bytes the line has sent since the last call, as its
// readings show them: what was sent across a change of interface or a reset
// of its counter is not counted.
func (e *egressMeter) takeSent() uint64 {
	n := e.sentSince
	e.sentSince = 0
	return n
}

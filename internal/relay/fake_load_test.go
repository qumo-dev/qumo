package relay

import (
	"github.com/qumo-dev/qumo/internal/hostmem"
	"github.com/qumo-dev/qumo/internal/hostnet"
)

// fakeLoad is the line and the memory a test monitor reads: the interface
// and bytes sent so far and the memory in use, which the test sets, and an
// error for each.
type fakeLoad struct {
	iface     string
	sentBytes uint64
	// step is added to sentBytes before each read, as a line carrying a
	// steady rate advances between ticks.
	step      uint64
	lineErr   error
	memory    hostmem.Usage
	memoryErr error
}

// line is the line's sent bytes, as hostnet.Read reports them.
func (f *fakeLoad) line() (hostnet.Line, error) {
	f.sentBytes += f.step
	if f.lineErr != nil {
		return hostnet.Line{}, f.lineErr
	}
	return hostnet.Line{Interface: f.iface, Sent: f.sentBytes}, nil
}

// usage is the relay's memory, as readMemory reports it.
func (f *fakeLoad) usage() (hostmem.Usage, error) { return f.memory, f.memoryErr }

package relay

import "github.com/qumo-dev/qumo/internal/hostmem"

// fakeLoad is the line and the memory a test monitor reads: the bytes sent so
// far and the memory in use, which the test sets, and an error for each.
type fakeLoad struct {
	sentBytes uint64
	// step is added to sentBytes before each read, as a line carrying a
	// steady rate advances between ticks.
	step      uint64
	lineErr   error
	memory    hostmem.Usage
	memoryErr error
}

// sent is the line's sent bytes, as hostnet.Read reports them.
func (f *fakeLoad) sent() (uint64, error) {
	f.sentBytes += f.step
	return f.sentBytes, f.lineErr
}

// usage is the relay's memory, as readMemory reports it.
func (f *fakeLoad) usage() (hostmem.Usage, error) { return f.memory, f.memoryErr }

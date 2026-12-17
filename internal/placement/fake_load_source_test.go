package placement

import "sync"

// fakeLoadSource is the relay's load as a test sets it, read by a Reporter
// from its own goroutine.
type fakeLoadSource struct {
	mu   sync.Mutex
	load Load
}

// read is the load as the test last set it.
func (f *fakeLoadSource) read() Load {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.load
}

// setFull sets whether the relay is full.
func (f *fakeLoadSource) setFull(full bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.load.Full = full
}

// setUnavailable sets whether the relay can admit no one.
func (f *fakeLoadSource) setUnavailable(unavailable bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.load.Unavailable = unavailable
}

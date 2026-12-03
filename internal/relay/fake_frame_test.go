package relay

import (
	"io"
	"time"

	"github.com/qumo-dev/gomoqt/moqt"
)

// fakeFrameSource is a test double that satisfies the frameSource interface.
// It returns a fixed set of pre-built payloads in order, then err (io.EOF when
// nil), simulating a MoQT group without requiring a real network connection.
type fakeFrameSource struct {
	frames [][]byte
	err    error

	pos       int
	cancelled bool
}

var _ frameSource = (*fakeFrameSource)(nil)

func (f *fakeFrameSource) ReadFrame(buf *moqt.Frame) error {
	if f.pos == len(f.frames) {
		if f.err != nil {
			return f.err
		}
		return io.EOF
	}
	buf.Reset()
	_, err := buf.Write(f.frames[f.pos])
	f.pos++
	return err
}

func (f *fakeFrameSource) CancelRead(moqt.GroupErrorCode) { f.cancelled = true }

// slowFrameSource wraps fakeFrameSource and introduces a configurable per-frame
// delay. It is used in tests that verify concurrent throughput improvements.
type slowFrameSource struct {
	fakeFrameSource
	delay time.Duration
}

func (s *slowFrameSource) ReadFrame(buf *moqt.Frame) error {
	if s.pos < len(s.frames) {
		time.Sleep(s.delay)
	}
	return s.fakeFrameSource.ReadFrame(buf)
}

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

// fakeSlowFrameSource wraps fakeFrameSource and sleeps delay before each frame, to
// keep a fill busy for a known time.
type fakeSlowFrameSource struct {
	fakeFrameSource
	delay time.Duration
}

func (s *fakeSlowFrameSource) ReadFrame(buf *moqt.Frame) error {
	if s.pos < len(s.frames) {
		time.Sleep(s.delay)
	}
	return s.fakeFrameSource.ReadFrame(buf)
}

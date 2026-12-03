package relay

import (
	"iter"
	"time"

	"github.com/qumo-dev/gomoqt/moqt"
)

// fakeFrameSource is a test double that satisfies the frameSource interface.
// It yields a fixed set of pre-built payloads in order, simulating a fully
// received MoQT group without requiring a real network connection.
type fakeFrameSource struct {
	frames [][]byte
}

func (f *fakeFrameSource) Frames(buf *moqt.Frame) iter.Seq[*moqt.Frame] {
	return func(yield func(*moqt.Frame) bool) {
		for _, data := range f.frames {
			buf.Reset()
			buf.Write(data)
			if !yield(buf) {
				return
			}
		}
	}
}

// fakeSlowFrameSource wraps fakeFrameSource and sleeps delay before each frame, to
// keep a fill busy for a known time.
type fakeSlowFrameSource struct {
	fakeFrameSource
	delay time.Duration
}

func (s *fakeSlowFrameSource) Frames(buf *moqt.Frame) iter.Seq[*moqt.Frame] {
	return func(yield func(*moqt.Frame) bool) {
		for _, data := range s.frames {
			time.Sleep(s.delay)
			buf.Reset()
			buf.Write(data)
			if !yield(buf) {
				return
			}
		}
	}
}

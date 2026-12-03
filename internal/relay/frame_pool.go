package relay

import (
	"sync"

	"github.com/qumo-dev/gomoqt/moqt"
)

const DefaultNewFrameCapacity int = 1500

var DefaultFramePool = NewFramePool(DefaultNewFrameCapacity)

type FramePool struct {
	Capacity int
	pool     sync.Pool
}

func NewFramePool(cap int) *FramePool {
	fp := &FramePool{
		Capacity: cap,
	}

	fp.pool.New = func() any {
		return moqt.NewFrame(fp.Capacity)
	}

	return fp
}

func (fp *FramePool) Get() *moqt.Frame {
	frame := fp.pool.Get().(*moqt.Frame)
	frame.Reset()
	return frame
}

// maxPooledFrame is the largest buffer Put keeps, so one huge frame does not
// leave a buffer of its size behind.
const maxPooledFrame = 1 << 20

func (fp *FramePool) Put(f *moqt.Frame) {
	if f != nil && f.Cap() > max(maxPooledFrame, fp.Capacity) {
		return
	}
	fp.pool.Put(f)
}

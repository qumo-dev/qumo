package relay

import (
	"sync"
	"testing"

	"github.com/qumo-dev/gomoqt/moqt"
	"github.com/stretchr/testify/assert"
)

func TestNewFramePool_Capacity(t *testing.T) {
	tests := map[string]int{
		"small":   100,
		"default": DefaultNewFrameCapacity,
		"large":   10000,
	}
	for name, capacity := range tests {
		t.Run(name, func(t *testing.T) {
			pool := NewFramePool(capacity)

			assert.Equal(t, capacity, pool.Get().Cap())
		})
	}
}

// A frame bigger than maxPooledFrame is not pooled, so one huge frame does not
// pin its buffer for every later Get.
func TestFramePool_Put_DropsHugeBuffers(t *testing.T) {
	pool := NewFramePool(100)
	for range 100 {
		pool.Put(moqt.NewFrame(maxPooledFrame + 1))
	}

	assert.LessOrEqual(t, pool.Get().Cap(), maxPooledFrame)
}

// A frame put back with data comes out of Get empty.
func TestFramePool_Get_ResetsReturnedFrame(t *testing.T) {
	pool := NewFramePool(DefaultNewFrameCapacity)
	frame := pool.Get()
	frame.Write([]byte("test data"))

	pool.Put(frame)

	assert.Zero(t, pool.Get().Len())
}

// Get and Put may be called from many goroutines at once. Run with -race.
func TestFramePool_Concurrent(t *testing.T) {
	pool := NewFramePool(DefaultNewFrameCapacity)

	var wg sync.WaitGroup
	for range 50 {
		wg.Go(func() {
			for range 1000 {
				frame := pool.Get()
				frame.Write([]byte("data"))
				pool.Put(frame)
			}
		})
	}
	wg.Wait()
}

// BenchmarkFramePool_NoPool is the baseline for BenchmarkFramePool_GetPut:
// a fresh frame for every write.
func BenchmarkFramePool_NoPool(b *testing.B) {
	for b.Loop() {
		frame := moqt.NewFrame(DefaultNewFrameCapacity)
		frame.Write([]byte("test"))
	}
}

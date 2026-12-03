package loadgen

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
)

// TestLaunchSubscribers_Burst pins the default: ramp 0 launches every session
// immediately, with no pacing window.
func TestLaunchSubscribers_Burst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var wg sync.WaitGroup
		var ran atomic.Int32
		start := time.Now()

		launches := launchSubscribers(t.Context(), &wg, 50, 0, func() { ran.Add(1) })
		wg.Wait()

		assert.Equal(t, 50, launches)
		assert.Equal(t, int32(50), ran.Load())
		assert.Zero(t, time.Since(start), "burst does not wait")
	})
}

// TestLaunchSubscribers_RampSpacing verifies the pacing contract: at R
// sessions/second the i-th session is launched at i/R seconds, so the 10th of
// 10 sessions at 200/s goes out at 45ms.
func TestLaunchSubscribers_RampSpacing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var wg sync.WaitGroup
		var ran atomic.Int32
		start := time.Now()

		launches := launchSubscribers(t.Context(), &wg, 10, 200, func() { ran.Add(1) })
		wg.Wait()

		assert.Equal(t, 10, launches)
		assert.Equal(t, int32(10), ran.Load())
		assert.Equal(t, 45*time.Millisecond, time.Since(start))
	})
}

// TestLaunchSubscribers_CancelMidRamp verifies the abort path: cancelling ctx
// mid-ramp stops further launches (so a Ctrl-C during a long ramp cannot leave
// an unbounded wait) and returns the count launched so far.
func TestLaunchSubscribers_CancelMidRamp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		var wg sync.WaitGroup
		var ran atomic.Int32
		done := make(chan int, 1)
		go func() {
			done <- launchSubscribers(ctx, &wg, 100, 1, func() { ran.Add(1) })
		}()

		// i=0 launches immediately; i=1's slot is 1s away — cancel before it.
		time.Sleep(300 * time.Millisecond)
		cancel()
		got := <-done
		wg.Wait()

		assert.Equal(t, 1, got, "only the first session launches before cancel")
		assert.Equal(t, int32(1), ran.Load())
	})
}

// TestRunSubscribe_NegativeRamp validates the flag surface: a negative ramp is
// rejected before any dialing happens.
func TestRunSubscribe_NegativeRamp(t *testing.T) {
	err := runSubscribe([]string{"--insecure", "--ramp", "-5", "10"})
	assert.ErrorContains(t, err, "--ramp must be >= 0")
}

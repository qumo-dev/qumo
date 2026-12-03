package relay

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
)

// waitTook runs b.Wait and returns what it answered and how long it slept on
// the bubble's clock.
func waitTook(ctx context.Context, b *DialBackoff) (bool, time.Duration) {
	start := time.Now()
	ok := b.Wait(ctx)
	return ok, time.Since(start)
}

func TestDialBackoff_Wait_ExponentialGrowth(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := DialBackoff{Base: 100 * time.Millisecond, Max: 10 * time.Second}

		for i, raw := range []time.Duration{100, 200, 400, 800, 1600} {
			raw *= time.Millisecond
			ok, took := waitTook(t.Context(), &b)

			assert.True(t, ok, "attempt %d", i)
			assert.GreaterOrEqual(t, took, raw*3/4, "attempt %d is at least 75%% of base·2^attempt", i)
			assert.LessOrEqual(t, took, raw*5/4, "attempt %d is at most 125%% of base·2^attempt", i)
		}
	})
}

// The delay stops growing at Max, also past the attempt where the exponent
// itself stops growing.
func TestDialBackoff_Wait_MaxCap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := DialBackoff{Base: 10 * time.Millisecond, Max: 50 * time.Millisecond}

		for i := range 12 {
			ok, took := waitTook(t.Context(), &b)

			assert.True(t, ok, "attempt %d", i)
			assert.LessOrEqual(t, took, 50*time.Millisecond*5/4, "attempt %d is capped at Max plus jitter", i)
			if i >= 3 { // 10ms·2^3 = 80ms is past Max
				assert.GreaterOrEqual(t, took, 50*time.Millisecond*3/4, "attempt %d waits Max less jitter", i)
			}
		}
	})
}

func TestDialBackoff_Wait_MaxAttempts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := DialBackoff{Base: 1 * time.Millisecond, Max: 10 * time.Millisecond, MaxAttempts: 3}

		assert.True(t, b.Wait(t.Context()), "attempt 0 should succeed")
		assert.True(t, b.Wait(t.Context()), "attempt 1 should succeed")
		assert.True(t, b.Wait(t.Context()), "attempt 2 should succeed (zero-indexed, attempt=0,1,2 = 3 tries)")
		assert.False(t, b.Wait(t.Context()), "attempt 3 should be rejected (maxAttempts=3)")
	})
}

func TestDialBackoff_Wait_ContextCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := DialBackoff{Base: 1 * time.Hour, Max: 2 * time.Hour}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		ok, took := waitTook(ctx, &b)

		assert.False(t, ok, "wait should return false on cancelled ctx")
		assert.Zero(t, took, "should return without waiting")
	})
}

func TestDialBackoff_Reset(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := DialBackoff{Base: 1 * time.Millisecond, Max: 10 * time.Millisecond, MaxAttempts: 2}
		b.Wait(t.Context())
		b.Wait(t.Context())
		assert.False(t, b.Wait(t.Context()), "should be exhausted")

		b.Reset()

		assert.Zero(t, b.Attempts(), "reset should zero attempt count")
		ok, took := waitTook(t.Context(), &b)
		assert.True(t, ok, "should succeed after reset")
		assert.LessOrEqual(t, took, time.Millisecond*5/4, "starts again from Base")
	})
}

// The zero value retries at once, without limit.
func TestDialBackoff_Wait_ZeroValue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var b DialBackoff

		for range 3 {
			ok, took := waitTook(t.Context(), &b)

			assert.True(t, ok)
			assert.Zero(t, took)
		}
	})
}

func TestDialBackoff_Attempts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := DialBackoff{Base: 1 * time.Millisecond, Max: 5 * time.Millisecond}

		for i := range 4 {
			assert.Equal(t, i, b.Attempts(), "attempt count before wait %d", i)
			b.Wait(t.Context())
		}
		assert.Equal(t, 4, b.Attempts(), "attempt count after 4 waits")
	})
}

//go:build integration

package integration

import (
	"context"
	"testing"
	"time"

	"github.com/qumo-dev/gomoqt/moqt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRelay_UpstreamMaxAge checks the Max Age a relay subscribes upstream
// with. moq-lite-06 reads 0 as the latest group only, which would let the
// publisher reset a group the relay is still receiving, so the relay asks for
// 400 ms, its own bound, whatever its subscriber asked for.
func TestRelay_UpstreamMaxAge(t *testing.T) {
	tests := map[string]struct {
		config *moqt.SubscribeConfig
	}{
		"a subscriber that sets none":   {config: nil},
		"a subscriber that asks for 2s": {config: &moqt.SubscribeConfig{MaxAge: 2 * time.Second}},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			addr, srv := startAuthRelay(t, authOff, nil)
			url := "https://" + addr + "/"
			const path = moqt.BroadcastPath("/live/maxage")

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			asked := make(chan time.Duration, 1)
			mux := moqt.NewTrackMux(0)
			mux.PublishFunc(ctx, path, func(tw *moqt.TrackWriter) {
				defer tw.Close()
				asked <- tw.TrackConfig().MaxAge
				// The relay answers its subscriber once a group arrives.
				if gw, err := tw.OpenGroup(ctx); err == nil && gw.WriteFrame(frameOf(1)) == nil && gw.Close() == nil {
					<-ctx.Done()
				}
			})
			dialOver(t, url, nil, mux)
			require.Eventually(t, routed(srv, path), 3*time.Second, 25*time.Millisecond)

			sub := dialOver(t, url, nil, moqt.NewTrackMux(0))
			_, err := sub.Subscribe(ctx, path, testTrack, tt.config)
			require.NoError(t, err)

			select {
			case got := <-asked:
				assert.Equal(t, 400*time.Millisecond, got)
			case <-ctx.Done():
				require.FailNow(t, "the publisher was never subscribed")
			}
		})
	}
}

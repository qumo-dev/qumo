//go:build integration

package integration

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/qumo-dev/gomoqt/moqt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRelay_Groups checks how a group's end reaches a subscriber through the
// relay: whole groups end cleanly however many frames they have, and a group
// that ended early is reset, so the subscriber can tell the two apart.
func TestRelay_Groups(t *testing.T) {
	tests := map[string]struct {
		frames    int
		reset     bool // the publisher resets the group after its frames
		wantWhole bool
		wantCode  moqt.GroupErrorCode // what the subscriber's stream is reset with
	}{
		"more frames than one cache block":  {frames: 600, wantWhole: true},
		"reset by the publisher":            {frames: 5, reset: true, wantCode: moqt.PublishAbortedErrorCode},
		"past the relay's limit on a group": {frames: 25_000, wantCode: moqt.InternalGroupErrorCode},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			server := &fakeAuth{grant: testGrant(t, "acme/**", "acme/**", 0)}
			addr, srv := startAuthRelay(t, server.authorize, nil)
			url := nativeURL(addr) + "/?jwt=a.b.c"
			const path = moqt.BroadcastPath("/acme/groups")

			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			next := make(chan struct{})
			mux := moqt.NewTrackMux(0)
			mux.PublishFunc(ctx, path, func(tw *moqt.TrackWriter) {
				defer tw.Close()
				gw, err := tw.OpenGroup(ctx)
				if err != nil {
					return
				}
				for range tt.frames {
					if gw.WriteFrame(frameOf(1)) != nil {
						break // the relay stopped the group
					}
					if tt.reset {
						time.Sleep(20 * time.Millisecond) // let it reach the subscriber before the reset
					}
				}
				if tt.reset {
					gw.CancelWrite(moqt.PublishAbortedErrorCode)
				} else if err := gw.Close(); err != nil && tt.wantWhole {
					return
				}
				select {
				case <-next:
				case <-ctx.Done():
					return
				}
				if gw, err = tw.OpenGroup(ctx); err != nil {
					return
				}
				if gw.WriteFrame(frameOf(1)) == nil && gw.Close() == nil {
					<-ctx.Done() // keep the track open while the group is read
				}
			})
			dialOver(t, url, nil, mux)
			require.Eventually(t, routed(srv, path), 3*time.Second, 25*time.Millisecond)
			sub := dialOver(t, url, nil, moqt.NewTrackMux(0))
			tr, err := sub.Subscribe(ctx, path, testTrack, nil)
			require.NoError(t, err)

			gr, err := tr.AcceptGroup(ctx)
			require.NoError(t, err)
			frames, err := readGroup(gr)

			if tt.wantWhole {
				assert.Equal(t, tt.frames, frames)
				assert.ErrorIs(t, err, io.EOF)
			} else {
				assert.NotErrorIs(t, err, io.EOF, "a group that ended early must not look whole")
				ge, ok := errors.AsType[*moqt.GroupError](err)
				if assert.True(t, ok, "reset, not %v", err) {
					assert.Equal(t, tt.wantCode, ge.GroupErrorCode())
				}
			}

			// The track goes on either way.
			close(next)
			gr, err = tr.AcceptGroup(ctx)
			require.NoError(t, err)
			frames, err = readGroup(gr)
			assert.Equal(t, 1, frames)
			assert.ErrorIs(t, err, io.EOF)
		})
	}
}

// frameOf returns a frame of n zero bytes.
func frameOf(n int) *moqt.Frame {
	f := moqt.NewFrame(n)
	if _, err := f.Write(make([]byte, n)); err != nil {
		panic(err) // Write fails on a nil frame only
	}
	return f
}

// readGroup reads gr to its end and returns its frames and what ended it.
func readGroup(gr *moqt.GroupReader) (int, error) {
	buf := moqt.NewFrame(64)
	for n := 0; ; n++ {
		if err := gr.ReadFrame(buf); err != nil {
			if errors.Is(err, io.EOF) {
				err = io.EOF
			}
			return n, err
		}
	}
}

package loadgen

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"log/slog"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/qumo-dev/gomoqt/moqt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/qumo-dev/qumo/internal/devcert"
)

const (
	testPath  = "/bench/carry"
	testTrack = "data"
)

// testRelay starts a MoQ server on a free loopback port and returns it with
// its address. handler serves each session; nil holds it open.
func testRelay(tb testing.TB, mux *moqt.TrackMux, handler func(*moqt.Session)) (*moqt.Server, string) {
	tb.Helper()
	ca, err := devcert.NewCA("loadgen-test", time.Hour)
	require.NoError(tb, err)
	cert, err := ca.Issue(devcert.Leaf{CommonName: "localhost", DNSNames: []string{"localhost"}, Validity: time.Hour})
	require.NoError(tb, err)

	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(tb, err)
	addr := pc.LocalAddr().String()
	require.NoError(tb, pc.Close())

	if handler == nil {
		handler = func(sess *moqt.Session) { <-sess.Context().Done() }
	}
	srv := &moqt.Server{
		Addr:       addr,
		TLSConfig:  &tls.Config{Certificates: []tls.Certificate{cert}, NextProtos: []string{moqt.NextProtoMOQ}},
		QUICConfig: &quic.Config{EnableDatagrams: true},
		TrackMux:   mux,
		Logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
		Handler:    moqt.HandleFunc(handler),
	}
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, moqt.ErrServerClosed) {
			tb.Logf("server: %v", err)
		}
	}()
	tb.Cleanup(func() { _ = srv.Close() }) // not actionable: test teardown
	return srv, addr
}

// testTarget is a dialTarget over the given relays, skipping verification of
// their test certificates.
func testTarget(tb testing.TB, addrs ...string) dialTarget {
	tb.Helper()
	target, err := newTarget(strings.Join(addrs, ","), "", testPath, testTrack, "", true, &quic.Config{EnableDatagrams: true})
	require.NoError(tb, err)
	return target
}

// drainRelay shuts srv down as a relay drains: GOAWAY to every session, and the
// sessions closed once the clients leave or after a few seconds.
func drainRelay(tb testing.TB, srv *moqt.Server) {
	tb.Helper()
	ctx, cancel := context.WithTimeout(tb.Context(), 5*time.Second)
	defer cancel()
	require.NoError(tb, srv.Shutdown(ctx), "every client left the draining relay before the deadline")
}

// writeGroups serves a subscription: limit groups of one frame each, 10 ms
// apart (forever when limit is 0), counting each in written. It returns
// when the subscription ends or after the last group.
func writeGroups(tw *moqt.TrackWriter, limit int, written *atomic.Int64) {
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for i := 0; limit == 0 || i < limit; i++ {
		select {
		case <-tw.Context().Done():
			return
		case <-tick.C:
		}
		gw, err := tw.OpenGroup(tw.Context())
		if err != nil {
			return
		}
		frame := moqt.NewFrame(16)
		_, _ = frame.Write(make([]byte, 16)) // not actionable: a frame buffer write does not fail
		if gw.WriteFrame(frame) == nil {
			written.Add(1)
		}
		_ = gw.Close() // not actionable: the subscriber's count is what the test asserts
	}
}

// A subscriber with --reconnect follows a drain: on the relay's GOAWAY it
// dials the next relay and receives the track there.
func TestSubscribeOne_Reconnect_FollowsADrain(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	var fromA, fromB atomic.Int64
	muxA := moqt.NewTrackMux(0)
	muxA.PublishFunc(ctx, testPath, func(tw *moqt.TrackWriter) {
		defer tw.Close()
		writeGroups(tw, 3, &fromA)
		<-tw.Context().Done()
	})
	muxB := moqt.NewTrackMux(0)
	muxB.PublishFunc(ctx, testPath, func(tw *moqt.TrackWriter) {
		defer tw.Close()
		writeGroups(tw, 0, &fromB)
	})
	a, addrA := testRelay(t, muxA, nil)
	_, addrB := testRelay(t, muxB, nil)
	var connected atomic.Int64
	got := make(chan int, 1)
	subCtx, stop := context.WithCancel(ctx)
	defer stop()

	go func() { got <- subscribeOne(subCtx, testTarget(t, addrA, addrB), time.Minute, true, &connected, nil) }()
	require.Eventually(t, func() bool { return fromA.Load() == 3 }, 10*time.Second, 10*time.Millisecond, "the subscriber receives from the first relay")
	drainRelay(t, a)
	require.Eventually(t, func() bool { return fromB.Load() >= 3 }, 10*time.Second, 10*time.Millisecond, "the subscriber moved to the next relay")
	stop()

	assert.Greater(t, <-got, 3, "frames of both relays were counted")
	assert.Equal(t, int64(1), connected.Load(), "a subscriber is counted connected once")
}

// A subscriber with --reconnect whose track ends on a live session (its
// publisher moved) subscribes again on the same session.
func TestSubscribeOne_Reconnect_SubscribesAgain(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	var served, written atomic.Int64
	mux := moqt.NewTrackMux(0)
	mux.PublishFunc(ctx, testPath, func(tw *moqt.TrackWriter) {
		defer tw.Close()
		served.Add(1)
		writeGroups(tw, 2, &written)
	})
	_, addr := testRelay(t, mux, nil)
	var connected atomic.Int64
	got := make(chan int, 1)
	subCtx, stop := context.WithCancel(ctx)
	defer stop()

	go func() { got <- subscribeOne(subCtx, testTarget(t, addr), time.Minute, true, &connected, nil) }()
	require.Eventually(t, func() bool { return served.Load() >= 2 && written.Load() >= 4 }, 10*time.Second, 10*time.Millisecond, "the track was subscribed again after it ended")
	stop()

	assert.GreaterOrEqual(t, <-got, 2, "frames before the track ended were counted")
	assert.Equal(t, int64(1), connected.Load(), "a subscriber is counted connected once")
}

// Without --reconnect, a subscriber ends with its first subscription, as a
// capacity run counts it.
func TestSubscribeOne_NoReconnect_EndsWithTheTrack(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	var served, written atomic.Int64
	mux := moqt.NewTrackMux(0)
	mux.PublishFunc(ctx, testPath, func(tw *moqt.TrackWriter) {
		defer tw.Close()
		served.Add(1)
		writeGroups(tw, 2, &written)
	})
	_, addr := testRelay(t, mux, nil)
	var connected atomic.Int64

	n := subscribeOne(ctx, testTarget(t, addr), time.Minute, false, &connected, nil)

	assert.Equal(t, 2, n)
	assert.Equal(t, int64(1), served.Load(), "the track was not subscribed again")
	assert.Equal(t, int64(1), connected.Load())
}

// subscribeAll serves a relay session that subscribes to the client's track
// and counts each frame it receives in got as it arrives.
func subscribeAll(got *atomic.Int64) func(*moqt.Session) {
	return func(sess *moqt.Session) {
		buf := moqt.NewFrame(64)
		for sess.Context().Err() == nil {
			tr, err := sess.Subscribe(sess.Context(), testPath, testTrack, nil)
			if err != nil {
				time.Sleep(10 * time.Millisecond)
				continue
			}
			for {
				gr, err := tr.AcceptGroup(sess.Context())
				if err != nil {
					break
				}
				for range gr.Frames(buf) {
					got.Add(1)
				}
			}
			tr.Close()
		}
	}
}

// The publisher follows a drain: on the relay's GOAWAY it dials the next
// relay and publishes there.
func TestPublishTrickle_FollowsADrain(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	var atA, atB atomic.Int64
	a, addrA := testRelay(t, moqt.NewTrackMux(0), subscribeAll(&atA))
	_, addrB := testRelay(t, moqt.NewTrackMux(0), subscribeAll(&atB))
	done := make(chan error, 1)
	pubCtx, stop := context.WithCancel(ctx)
	defer stop()

	go func() { done <- publishTrickle(pubCtx, testTarget(t, addrA, addrB), 50, 16) }()
	require.Eventually(t, func() bool { return atA.Load() > 0 }, 10*time.Second, 10*time.Millisecond, "the publisher publishes to the first relay")
	drainRelay(t, a)
	require.Eventually(t, func() bool { return atB.Load() > 0 }, 10*time.Second, 10*time.Millisecond, "the publisher moved to the next relay")
	stop()

	assert.NoError(t, <-done, "a stop is clean")
}

// The publisher's first dial must succeed: a wrong --relay is an error, not a
// silent retry.
func TestPublishTrickle_FirstDialFails(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()

	err := publishTrickle(ctx, testTarget(t, "127.0.0.1:1"), 50, 16)

	assert.ErrorContains(t, err, "dial relay 127.0.0.1:1")
}

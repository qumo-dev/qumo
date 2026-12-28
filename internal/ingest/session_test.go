package ingest

import (
	"testing"
	"time"

	"github.com/qumo-dev/gomoqt/moqt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/qumo-dev/qumo/token"
)

func TestNewSession_RejectsInvalidPath(t *testing.T) {
	tests := map[string]struct {
		path moqt.BroadcastPath
	}{
		"empty":                 {""},
		"missing leading slash": {"live/camera"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := NewSession(moqt.NewTrackMux(0), tt.path)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "invalid broadcast path")
		})
	}
}

func TestNewSession_AcceptsValidPath(t *testing.T) {
	sess, err := NewSession(moqt.NewTrackMux(0), "/live/camera")
	require.NoError(t, err)
	defer sess.Close()
}

// TestSession_OptIn verifies an opt-in is announced beside the broadcast,
// redirecting to it, and withdrawn at its lapse, without the broadcast.
func TestSession_OptIn(t *testing.T) {
	mux := moqt.NewTrackMux(0)
	sess, err := NewSession(mux, "/live/cam")
	require.NoError(t, err)
	defer sess.Close()

	sess.OptIn(token.OptInHLS, time.Now().Add(200*time.Millisecond))

	assert.True(t, published(mux, "/.hls/live/cam"))
	assert.Eventually(t, func() bool { return !published(mux, "/.hls/live/cam") }, 3*time.Second, 20*time.Millisecond,
		"withdrawn at its lapse")
	assert.True(t, published(mux, "/live/cam"), "the broadcast plays on")
}

// TestSession_OptInClosed verifies an opt-in that never lapses is withdrawn
// when the session closes.
func TestSession_OptInClosed(t *testing.T) {
	mux := moqt.NewTrackMux(0)
	sess, err := NewSession(mux, "/live/cam")
	require.NoError(t, err)

	sess.OptIn(token.OptInHLS, time.Time{})
	assert.True(t, published(mux, "/.hls/live/cam"))

	sess.Close()
	assert.Eventually(t, func() bool { return !published(mux, "/.hls/live/cam") }, 3*time.Second, 20*time.Millisecond,
		"withdrawn with the session")
}

// TestSession_MediaBytes verifies a session counts the media pushed into it,
// the payload of every frame.
func TestSession_MediaBytes(t *testing.T) {
	sess, err := NewSession(moqt.NewTrackMux(0), "/live/cam")
	require.NoError(t, err)
	defer sess.Close()

	sess.PushVideo(0, make([]byte, 1000), true)
	sess.PushAudio(0, make([]byte, 100))
	sess.PushAudioFrames([]int64{0, 21}, [][]byte{make([]byte, 10), make([]byte, 20)})

	assert.Equal(t, uint64(1130), sess.MediaBytes())
}

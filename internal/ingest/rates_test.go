package ingest

import (
	"context"
	"sync"
	"testing"

	"github.com/qumo-dev/gomoqt/moqt"
	"github.com/qumo-dev/gomoqt/msf"
	"github.com/qumo-dev/qumo/internal/mediarate"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// catalogTrack returns the catalog entry of the track named name.
func catalogTrack(t *testing.T, h *ingestHandler, name string) msf.Track {
	t.Helper()
	for _, tr := range h.broadcast.Catalog().Tracks {
		if tr.Name == name {
			return tr
		}
	}
	require.FailNow(t, "no track "+name)
	return msf.Track{}
}

func testAVC(sps []byte) *AVCConfig {
	return &AVCConfig{
		ProfileIDC: 66, LevelIDC: 31, NALULenSize: 4,
		SPS: [][]byte{sps}, PPS: [][]byte{{0x68, 0xEB}},
		Width: 1280, Height: 720,
	}
}

// A video track states the rates MSF requires from the start: the SPS's frame
// rate when it declares one, and estimates otherwise.
func TestRegisterVideo_Rates(t *testing.T) {
	tests := map[string]struct {
		sps           []byte
		wantFramerate int64
	}{
		"the SPS declares 25 fps":  {sps: testSPS(timing(1, 50, false)), wantFramerate: 25},
		"the SPS declares no rate": {sps: testSPS(nil), wantFramerate: mediarate.DefaultFramerate},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			h, err := newIngestHandler(context.Background())
			require.NoError(t, err)

			require.NoError(t, h.registerVideo(testAVC(tt.sps)))

			tr := catalogTrack(t, h, "video")
			require.NotNil(t, tr.Framerate)
			require.NotNil(t, tr.Bitrate)
			assert.Equal(t, tt.wantFramerate, *tr.Framerate)
			assert.Equal(t, mediarate.NominalVideoBitrate(1280, 720), *tr.Bitrate)
		})
	}
}

// pushVideo observes groups first to last (exclusive) of one second each, at
// fps frames a second and bytesPerGroup bytes a group.
func pushVideo(h *ingestHandler, fps, bytesPerGroup, first, last int) {
	for g := first; g < last; g++ {
		for i := range fps {
			ts := int64(g)*1_000_000 + int64(i)*1_000_000/int64(fps)
			h.observe("video", ts, bytesPerGroup/fps, i == 0)
		}
	}
}

// Once two seconds of whole groups are measured, the catalog states the
// measured bitrate, and the measured frame rate unless the SPS declared one.
func TestIngestHandler_Observe_StatesMeasuredRates(t *testing.T) {
	tests := map[string]struct {
		sps           []byte
		wantFramerate int64
	}{
		"a measured frame rate":        {sps: testSPS(nil), wantFramerate: 24},
		"the SPS's frame rate is kept": {sps: testSPS(timing(1, 50, false)), wantFramerate: 25},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			h, err := newIngestHandler(context.Background())
			require.NoError(t, err)
			require.NoError(t, h.registerVideo(testAVC(tt.sps)))

			// 24 fps, 375,000 bytes a second: 3 Mbit/s.
			pushVideo(h, 24, 375_000, 0, 2)
			assert.Equal(t, mediarate.NominalVideoBitrate(1280, 720), *catalogTrack(t, h, "video").Bitrate, "not before two seconds")
			pushVideo(h, 24, 375_000, 2, 3) // the third group's start ends the second

			tr := catalogTrack(t, h, "video")
			assert.Equal(t, int64(3_000_000), *tr.Bitrate)
			assert.Equal(t, tt.wantFramerate, *tr.Framerate)
		})
	}
}

func TestIngestHandler_Observe_Audio(t *testing.T) {
	h, err := newIngestHandler(context.Background())
	require.NoError(t, err)
	require.NoError(t, h.registerAudio(&AACConfig{ObjectType: 2, SampleRate: 48_000, ChannelConfig: 2}))
	assert.Equal(t, int64(128_000), *catalogTrack(t, h, "audio").Bitrate, "estimated for stereo")

	// AAC at 48 kHz, 1024 samples a frame, 192 bytes a frame: 72 kbit/s.
	for k := int64(0); k <= 100; k++ {
		h.observe("audio", k*1_000_000*1024/48_000, 192, true)
	}

	assert.InDelta(t, 72_000, *catalogTrack(t, h, "audio").Bitrate, 100)
}

// Video and audio measured on goroutines of their own both reach the catalog:
// one track's update does not undo the other's.
func TestIngestHandler_Observe_VideoAndAudioConcurrently(t *testing.T) {
	for range 50 {
		h, err := newIngestHandler(context.Background())
		require.NoError(t, err)
		require.NoError(t, h.registerVideo(testAVC(testSPS(nil))))
		require.NoError(t, h.registerAudio(&AACConfig{ObjectType: 2, SampleRate: 48_000, ChannelConfig: 2}))

		var wg sync.WaitGroup
		wg.Go(func() { pushVideo(h, 24, 375_000, 0, 3) })
		wg.Go(func() {
			for k := int64(0); k <= 100; k++ {
				h.observe("audio", k*1_000_000*1024/48_000, 192, true)
			}
		})
		wg.Wait()

		require.Equal(t, int64(3_000_000), *catalogTrack(t, h, "video").Bitrate)
		require.InDelta(t, 72_000, *catalogTrack(t, h, "audio").Bitrate, 100)
	}
}

// Registering a track again measures it afresh.
func TestIngestHandler_Observe_RegisteredAgain(t *testing.T) {
	h, err := newIngestHandler(context.Background())
	require.NoError(t, err)
	require.NoError(t, h.registerVideo(testAVC(testSPS(nil))))
	pushVideo(h, 24, 375_000, 0, 2)

	require.NoError(t, h.registerVideo(testAVC(testSPS(nil))))
	pushVideo(h, 24, 375_000, 2, 4)

	assert.Equal(t, mediarate.NominalVideoBitrate(1280, 720), *catalogTrack(t, h, "video").Bitrate, "two groups since registered again, the second not yet ended")
}

// Frames pushed through a Session are measured: its push methods report every
// frame, video by keyframe and audio by the group it is pushed in.
func TestSession_Push_StatesMeasuredRates(t *testing.T) {
	sess, err := NewSession(moqt.NewTrackMux(0), "/live/rates")
	require.NoError(t, err)
	defer sess.Close()
	require.NoError(t, sess.RegisterVideo(testAVC(testSPS(nil))))
	require.NoError(t, sess.RegisterAudio(&AACConfig{ObjectType: 2, SampleRate: 48_000, ChannelConfig: 2}))

	// Three groups of a second of 24 fps video, 375,000 bytes each: 3 Mbit/s.
	for g := range 3 {
		for i := range 24 {
			sess.PushVideo(int64(g)*1_000_000+int64(i)*1_000_000/24, make([]byte, 375_000/24), i == 0)
		}
	}
	sess.PushVideo(3_000_000, make([]byte, 100), true)
	// AAC at 48 kHz in groups of three frames of 192 bytes: 72 kbit/s.
	const frameUS = 1_000_000 * 1024 / 48_000
	for k := int64(0); k < 120; k += 3 {
		sess.PushAudioFrames(
			[]int64{k * frameUS, (k + 1) * frameUS, (k + 2) * frameUS},
			[][]byte{make([]byte, 192), make([]byte, 192), make([]byte, 192)})
	}

	video := catalogTrack(t, sess.handler, "video")
	assert.Equal(t, int64(3_000_000), *video.Bitrate)
	assert.Equal(t, int64(24), *video.Framerate)
	assert.InDelta(t, 72_000, *catalogTrack(t, sess.handler, "audio").Bitrate, 100)
}

// A frame of a track not registered is ignored.
func TestIngestHandler_Observe_Unregistered(t *testing.T) {
	h, err := newIngestHandler(context.Background())
	require.NoError(t, err)

	assert.NotPanics(t, func() { h.observe("video", 0, 100, true) })
}

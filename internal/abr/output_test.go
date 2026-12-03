package abr

import (
	"encoding/base64"
	"testing"
	"time"

	"github.com/qumo-dev/gomoqt/moqt"
	"github.com/qumo-dev/gomoqt/msf"
	"github.com/qumo-dev/qumo/internal/mediarate"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func catalogTrack(t *testing.T, o *outputBroadcast, name string) msf.Track {
	t.Helper()
	for _, tr := range o.b.Catalog().Tracks {
		if tr.Name == name {
			return tr
		}
	}
	t.Fatalf("catalog has no track %s", name)
	return msf.Track{}
}

func TestOutputBroadcastAddTrack(t *testing.T) {
	o, err := newOutputBroadcast()
	require.NoError(t, err)
	defer o.close()

	video := videoTrackOf("video")
	video.Codec = "avc1.64001f"
	require.NoError(t, o.addTrack(video, []byte{1, 2, 3}, defaultVideoInfo, newTrack()))

	got := catalogTrack(t, o, "video")
	assert.Equal(t, "video", got.InitRef, "init data is listed under the track's name")
	list := o.b.Catalog().InitDataList
	require.Len(t, list, 1)
	assert.Equal(t, "video", list[0].ID)
	assert.Equal(t, "inline", list[0].Type)
	assert.Equal(t, base64.StdEncoding.EncodeToString([]byte{1, 2, 3}), list[0].Data)

	// Adding it again, with a new configuration, replaces both.
	require.NoError(t, o.addTrack(video, []byte{4, 5}, defaultVideoInfo, newTrack()))
	list = o.b.Catalog().InitDataList
	require.Len(t, list, 1, "replaced, not listed twice")
	assert.Equal(t, base64.StdEncoding.EncodeToString([]byte{4, 5}), list[0].Data)
	assert.Len(t, o.b.Catalog().Tracks, 1)

	// A track without init data references none.
	audio := msf.Track{Name: "audio", Packaging: msf.PackagingLOC, Role: msf.RoleAudio, IsLive: new(true), Codec: "opus", Bitrate: new(int64(64_000)), SampleRate: new(int64(48_000)), ChannelConfig: "2"}
	require.NoError(t, o.addTrack(audio, nil, defaultAudioInfo, newTrack()))
	assert.Empty(t, catalogTrack(t, o, "audio").InitRef)
	assert.Len(t, o.b.Catalog().InitDataList, 1)
}

func TestOutputBroadcastTrackInfo(t *testing.T) {
	o, err := newOutputBroadcast()
	require.NoError(t, err)
	defer o.close()
	info := moqt.PublishInfo{Priority: 7, MaxAge: 1500 * time.Millisecond, Timescale: 90_000}
	require.NoError(t, o.addTrack(videoTrackOf("video"), nil, info, newTrack()))

	got, ok := o.TrackInfo("/any", "video")
	assert.True(t, ok)
	assert.Equal(t, info, got, "the source's publisher properties are passed on")

	got, ok = o.TrackInfo("/any", o.b.CatalogTrackName())
	assert.True(t, ok)
	assert.Equal(t, catalogInfo, got)

	_, ok = o.TrackInfo("/any", "nope")
	assert.False(t, ok)
}

func TestOutputBroadcastSetRates(t *testing.T) {
	tests := map[string]struct {
		framerate     bool
		wantFramerate int64
	}{
		"a measured frame rate":       {framerate: true, wantFramerate: 24},
		"a frame rate the source set": {framerate: false, wantFramerate: 30},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			o, err := newOutputBroadcast()
			require.NoError(t, err)
			defer o.close()
			require.NoError(t, o.addTrack(videoTrackOf("video"), nil, defaultVideoInfo, newTrack()))
			require.NoError(t, o.addTrack(videoTrackOf("video-360p"), nil, defaultVideoInfo, newTrack()))

			require.NoError(t, o.setRates("video", mediarate.Rates{Bitrate: 5_000_000, Framerate: 24}, tt.framerate))

			assert.EqualValues(t, 5_000_000, *catalogTrack(t, o, "video").Bitrate)
			assert.EqualValues(t, 1_000_000, *catalogTrack(t, o, "video-360p").Bitrate, "a rendition keeps its target")
			assert.Equal(t, tt.wantFramerate, *catalogTrack(t, o, "video").Framerate)
			assert.Equal(t, tt.wantFramerate, *catalogTrack(t, o, "video-360p").Framerate, "renditions keep the source's frames")
			assert.Equal(t, tt.wantFramerate, o.videoFramerate())
		})
	}
}

func TestOutputBroadcastSetRates_UnknownTrack(t *testing.T) {
	o, err := newOutputBroadcast()
	require.NoError(t, err)
	defer o.close()

	assert.Error(t, o.setRates("nope", mediarate.Rates{Bitrate: 1, Framerate: 1}, true))
	assert.Equal(t, int64(mediarate.DefaultFramerate), o.videoFramerate(), "no video yet")
}

// videoTrackOf returns a LOC video track named name with the fields MSF
// requires: 1 Mbit/s at 30 fps.
func videoTrackOf(name string) msf.Track {
	return msf.Track{
		Name: name, Packaging: msf.PackagingLOC, Role: msf.RoleVideo, IsLive: new(true),
		Codec: "avc1.42c01e", Bitrate: new(int64(1_000_000)), Framerate: new(int64(30)),
	}
}

// A size learned after the track was added (an Annex B source's) is stated
// in the catalog, keeping what else the entry states.
func TestOutputBroadcastSetSize(t *testing.T) {
	o, err := newOutputBroadcast()
	require.NoError(t, err)
	defer o.close()
	require.NoError(t, o.addTrack(videoTrackOf("video"), nil, defaultVideoInfo, newTrack()))

	require.NoError(t, o.setSize("video", 640, 360, "360p (source)"))
	got := catalogTrack(t, o, "video")
	require.NotNil(t, got.Width)
	require.NotNil(t, got.Height)
	assert.EqualValues(t, 640, *got.Width)
	assert.EqualValues(t, 360, *got.Height)
	assert.Equal(t, "360p (source)", got.Label)
	assert.Equal(t, "avc1.42c01e", got.Codec)

	assert.Error(t, o.setSize("nope", 1, 1, ""))
}

// A source track from a catalog written before MSF draft-02 lacks the rates
// draft-02 requires; its output entry estimates them, and keeps those it has.
func TestOutputTrack_EstimatesRequiredRates(t *testing.T) {
	tests := map[string]struct {
		in            msf.Track
		wantBitrate   int64
		wantFramerate *int64
	}{
		"video without rates": {
			in:          msf.Track{Role: msf.RoleVideo, Width: new(int64(1280)), Height: new(int64(720))},
			wantBitrate: mediarate.NominalVideoBitrate(1280, 720), wantFramerate: new(int64(mediarate.DefaultFramerate)),
		},
		"video of unknown size": {
			in:          msf.Track{Role: msf.RoleVideo},
			wantBitrate: mediarate.NominalVideoBitrate(0, 0), wantFramerate: new(int64(mediarate.DefaultFramerate)),
		},
		"video with its rates": {
			in:          msf.Track{Role: msf.RoleVideo, Bitrate: new(int64(4_000_000)), Framerate: new(int64(60))},
			wantBitrate: 4_000_000, wantFramerate: new(int64(60)),
		},
		"stereo audio without a bitrate": {
			in:          msf.Track{Role: msf.RoleAudio, ChannelConfig: "2"},
			wantBitrate: 128_000,
		},
		"audio with a bitrate": {
			in:          msf.Track{Role: msf.RoleAudio, ChannelConfig: "2", Bitrate: new(int64(96_000))},
			wantBitrate: 96_000,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			got := outputTrack(tt.in)
			require.NotNil(t, got.Bitrate)
			assert.Equal(t, tt.wantBitrate, *got.Bitrate)
			assert.Equal(t, tt.wantFramerate, got.Framerate)
		})
	}
}

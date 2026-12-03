package mediarate

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestNominalVideoBitrate(t *testing.T) {
	tests := map[string]struct {
		width, height int
		want          int64
	}{
		"1080p":             {width: 1920, height: 1080, want: 6_220_800},
		"720p":              {width: 1280, height: 720, want: 2_764_800},
		"tiny, at least":    {width: 160, height: 90, want: 300_000},
		"unknown, at least": {width: 0, height: 0, want: 300_000},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tt.want, NominalVideoBitrate(tt.width, tt.height))
		})
	}
}

func TestNominalAudioBitrate(t *testing.T) {
	tests := map[string]struct {
		channels int
		want     int64
	}{
		"stereo":            {channels: 2, want: 128_000},
		"mono":              {channels: 1, want: 64_000},
		"unknown, at least": {channels: 0, want: 64_000},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tt.want, NominalAudioBitrate(tt.channels))
		})
	}
}

// addGroups feeds m groups of one second, 25 frames each, of the given sizes
// in bytes, from ts, and returns the timestamp after them and whether m
// reported before the last group ended.
func addGroups(m *Meter, ts uint64, sizes ...int) (uint64, bool) {
	reported := false
	for _, size := range sizes {
		for i := range 25 {
			if _, ok := m.Add(ts+uint64(i)*40_000, size/25, i == 0); ok {
				reported = true
			}
		}
		ts += 1_000_000
	}
	return ts, reported
}

func TestMeter_Video(t *testing.T) {
	var m Meter
	// Two groups of a second; the second is the larger, at 2 Mbit/s.
	ts, reported := addGroups(&m, 7_000_000, 125_000, 250_000)
	assert.False(t, reported, "not before the second group has ended")

	got, ok := m.Add(ts, 1000, true)

	assert.True(t, ok)
	assert.Equal(t, Rates{Bitrate: 2_000_000, Framerate: 25}, got)
	_, ok = m.Add(ts+1_000_000, 1000, true)
	assert.False(t, ok, "reported once")
}

func TestMeter_LongGroup(t *testing.T) {
	var m Meter
	// One group of four seconds at 30 fps is enough on its own.
	for i := range 120 {
		_, ok := m.Add(uint64(i)*33_333, 10_000, i == 0)
		assert.False(t, ok)
	}

	got, ok := m.Add(4_000_000, 10_000, true)

	assert.True(t, ok)
	assert.Equal(t, Rates{Bitrate: 2_400_000, Framerate: 30}, got)
}

func TestMeter_Audio(t *testing.T) {
	var m Meter
	// One-frame groups of AAC at 48 kHz: 1024 samples, 21.33 ms, 341 bytes
	// (128 kbit/s).
	var got Rates
	ok := false
	for k := uint64(0); !ok && k < 200; k++ {
		got, ok = m.Add(k*1_000_000*1024/48_000, 341, true)
	}

	assert.True(t, ok)
	assert.InDelta(t, 128_000, got.Bitrate, 200)
	assert.Equal(t, int64(47), got.Framerate, "AAC frames a second")
}

func TestMeter_FramesBeforeTheFirstGroup(t *testing.T) {
	var m Meter
	// Frames before the first group start are not counted.
	m.Add(0, 1_000_000, false)
	ts, _ := addGroups(&m, 1_000_000, 125_000, 125_000)

	got, ok := m.Add(ts, 1000, true)

	assert.True(t, ok)
	assert.Equal(t, int64(1_000_000), got.Bitrate)
}

func TestMeter_TimestampNotAdvancing(t *testing.T) {
	var m Meter
	m.Add(5_000_000, 1000, true)

	_, ok := m.Add(5_000_000, 1000, true)

	assert.False(t, ok, "a group of no duration measures nothing")
}

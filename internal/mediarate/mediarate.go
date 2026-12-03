// Package mediarate gives the bitrate and frame rate an MSF catalog states for
// a LOC track (draft-ietf-moq-msf-02 §5.2.4.1 requires bitrate and framerate on
// video, bitrate on audio) before they can be measured, and measures them from
// the track's first groups so the catalog can state the measured values.
package mediarate

// DefaultFramerate is the frame rate stated for a video track whose source
// declares none, until it is measured.
const DefaultFramerate = 30

// NominalVideoBitrate is the bitrate stated for a video track of width x
// height whose source declares none, until it is measured: 0.1 bit per pixel at
// DefaultFramerate (about 6 Mbit/s for 1080p), and at least 300 kbit/s.
func NominalVideoBitrate(width, height int) int64 {
	return max(int64(width)*int64(height)*DefaultFramerate/10, 300_000)
}

// NominalAudioBitrate is the bitrate stated for an audio track of channels
// channels whose source declares none, until it is measured: 64 kbit/s a
// channel, and at least 64 kbit/s.
func NominalAudioBitrate(channels int) int64 {
	return int64(max(channels, 1)) * 64_000
}

// minSpan is how much of a track, in microseconds of its timestamps, a Meter
// measures before it states rates: enough for a few audio frames to average
// out, and at least one whole group of video.
const minSpan = 2_000_000

// Rates are a track's measured bitrate, in bit/s, and frame rate, in frames a
// second rounded to the nearest.
type Rates struct {
	Bitrate   int64
	Framerate int64
}

// A Meter measures a track's rates from its first whole groups, spanning at
// least two seconds. Its bitrate is the highest of a group, as MSF's bitrate is
// a maximum; its frame rate is the frames of the measured groups over their
// span. It reports once.
type Meter struct {
	start  uint64 // timestamp of the group being measured, in µs
	bytes  int64  // bytes of the group being measured
	frames int64  // frames of the group being measured
	open   bool   // a group is being measured

	first     uint64 // timestamp of the first measured group, in µs
	allFrames int64  // frames of the measured groups
	maxRate   int64  // highest group bitrate, in bit/s
	done      bool
}

// Add counts a frame of n bytes stamped ts microseconds; groupStart reports
// that it opens a group. Once the whole groups seen span two seconds, it
// returns their rates, and true, once.
func (m *Meter) Add(ts uint64, n int, groupStart bool) (Rates, bool) {
	if m.done {
		return Rates{}, false
	}
	if groupStart {
		if m.open && ts > m.start {
			m.maxRate = max(m.maxRate, m.bytes*8*1_000_000/int64(ts-m.start))
			m.allFrames += m.frames
			if span := ts - m.first; span >= minSpan {
				m.done = true
				return Rates{
					Bitrate:   m.maxRate,
					Framerate: (m.allFrames*1_000_000 + int64(span)/2) / int64(span),
				}, true
			}
		}
		if !m.open {
			m.first = ts
		}
		m.start, m.bytes, m.frames, m.open = ts, 0, 0, true
	}
	if m.open {
		m.bytes += int64(n)
		m.frames++
	}
	return Rates{}, false
}

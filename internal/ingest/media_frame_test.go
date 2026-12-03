package ingest

import (
	"bytes"
	"testing"

	"github.com/qumo-dev/gomoqt/moqt"
	"github.com/stretchr/testify/assert"
)

func TestQuicVarintLen(t *testing.T) {
	tests := map[string]struct {
		val  uint64
		want int
	}{
		"zero":        {0, 1},
		"max 1-byte":  {63, 1},
		"min 2-byte":  {64, 2},
		"max 2-byte":  {16383, 2},
		"min 4-byte":  {16384, 4},
		"max 4-byte":  {1073741823, 4},
		"min 8-byte":  {1073741824, 8},
		"large value": {1_000_000_000_000, 8},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tt.want, quicVarintLen(tt.val))
		})
	}
}

func TestPutQuicVarint_RoundTrip(t *testing.T) {
	values := []uint64{0, 1, 63, 64, 16383, 16384, 1073741823, 1073741824, 1_000_000}

	for _, v := range values {
		buf := make([]byte, 8)
		n := putQuicVarint(buf, v)
		assert.Equal(t, quicVarintLen(v), n, "value=%d", v)

		got, consumed := readQuicVarint(buf[:n])
		assert.Equal(t, v, got, "value=%d", v)
		assert.Equal(t, n, consumed, "the 2-bit prefix encodes the length, value=%d", v)
	}
}

func TestBuildMediaFrame(t *testing.T) {
	tests := map[string]struct {
		timestampUS int64
		data        []byte
		want        []byte
	}{
		"zero timestamp": {
			timestampUS: 0,
			data:        []byte{0x01},
			want:        []byte{0x00, 0x01, 0x01}, // [ts=0][len=1][data]
		},
		"4-byte timestamp": {
			timestampUS: 42_000,
			data:        []byte{0xDE, 0xAD, 0xBE, 0xEF},
			want:        []byte{0x80, 0x00, 0xA4, 0x10, 0x04, 0xDE, 0xAD, 0xBE, 0xEF}, // [ts=42000][len=4][data]
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tt.want, buildMediaFrame(tt.timestampUS, tt.data))
		})
	}
}

func TestWriteMediaFrame_SetsTimestamp(t *testing.T) {
	tests := map[string]struct {
		timestampUS int64
		want        uint64
	}{
		"last value of a 32-bit ms clock": {timestampUS: (1<<32 - 1) * 1000, want: (1<<32 - 1) * 1000},
		"negative composition offset":     {timestampUS: -1, want: 0},
		"past what a frame carries":       {timestampUS: 1 << 61, want: 1<<61 - 1},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			f := moqt.NewFrame(32)

			writeMediaFrame(f, tt.timestampUS, []byte{1})

			assert.Equal(t, tt.want, f.Timestamp)
			envelope, _ := decodeMediaFrameBody(f.Body())
			assert.Equal(t, int64(tt.want), envelope, "the envelope carries the same timestamp")
		})
	}
}

// TestWriteMediaFrame_EquivalentToBuild proves the direct-to-frame path used by
// Session.PushVideo/PushAudio produces byte-identical output to buildMediaFrame
// across varint width boundaries (1/2/4-byte timestamps and data lengths), and
// that mediaFrameSize predicts its length exactly.
func TestWriteMediaFrame_EquivalentToBuild(t *testing.T) {
	tests := map[string]struct {
		ts   int64
		data []byte
	}{
		"zero ts, tiny data": {0, []byte{0x01}},
		"1-byte ts":          {50, []byte("hello")},
		"2-byte ts (90000)":  {90_000, bytes.Repeat([]byte{0xAB}, 200)},
		"4-byte ts (1e9)":    {1_000_000_000, bytes.Repeat([]byte{0xCD}, 70_000)}, // data len crosses 2→4 byte varint
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			size := mediaFrameSize(tt.ts, len(tt.data))
			f := moqt.NewFrame(size)
			writeMediaFrame(f, tt.ts, tt.data)

			assert.Equal(t, size, f.Len(), "mediaFrameSize matches the bytes written")
			assert.Equal(t, buildMediaFrame(tt.ts, tt.data), f.Body(), "frame body is byte-identical to buildMediaFrame")
		})
	}
}

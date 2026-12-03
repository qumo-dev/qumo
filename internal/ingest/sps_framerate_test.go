package ingest

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// spsWriter builds an H.264 SPS bit by bit.
type spsWriter struct {
	bits []byte // one 0 or 1 per bit
}

func (w *spsWriter) put(n int, v uint64) {
	for i := n - 1; i >= 0; i-- {
		w.bits = append(w.bits, byte(v>>i)&1)
	}
}

func (w *spsWriter) ue(v uint64) {
	v++
	n := 0
	for x := v; x > 1; x >>= 1 {
		n++
	}
	w.put(n, 0)
	w.put(n+1, v)
}

// bytes returns the bits with the RBSP trailing bits, as a NAL unit with
// emulation prevention bytes inserted.
func (w *spsWriter) bytes() []byte {
	w.put(1, 1)
	for len(w.bits)%8 != 0 {
		w.put(1, 0)
	}
	var rbsp []byte
	for i := 0; i < len(w.bits); i += 8 {
		var b byte
		for _, bit := range w.bits[i : i+8] {
			b = b<<1 | bit
		}
		rbsp = append(rbsp, b)
	}
	var nal []byte
	zeros := 0
	for _, b := range rbsp {
		if zeros >= 2 && b <= 3 {
			nal = append(nal, 3)
			zeros = 0
		}
		nal = append(nal, b)
		if b == 0 {
			zeros++
		} else {
			zeros = 0
		}
	}
	return nal
}

// testSPS returns a 1280x720 Baseline SPS; vui writes its vui_parameters, or
// nil for none.
func testSPS(vui func(w *spsWriter)) []byte {
	w := &spsWriter{}
	w.put(8, 0x67) // NAL header
	w.put(8, 66)   // profile_idc: Baseline
	w.put(8, 0)    // constraint flags
	w.put(8, 31)   // level_idc
	w.ue(0)        // seq_parameter_set_id
	w.ue(0)        // log2_max_frame_num_minus4
	w.ue(0)        // pic_order_cnt_type
	w.ue(0)        // log2_max_pic_order_cnt_lsb_minus4
	w.ue(1)        // max_num_ref_frames
	w.put(1, 0)    // gaps_in_frame_num_value_allowed_flag
	w.ue(79)       // pic_width_in_mbs_minus1: 1280
	w.ue(44)       // pic_height_in_map_units_minus1: 720
	w.put(1, 1)    // frame_mbs_only_flag
	w.put(1, 1)    // direct_8x8_inference_flag
	w.put(1, 0)    // frame_cropping_flag
	if vui == nil {
		w.put(1, 0)
	} else {
		w.put(1, 1)
		vui(w)
	}
	return w.bytes()
}

// timing writes vui_parameters with the given flags before timing_info.
func timing(units, scale uint64, extended bool) func(w *spsWriter) {
	return func(w *spsWriter) {
		if extended {
			w.put(1, 1)         // aspect_ratio_info_present_flag
			w.put(8, 255)       // Extended_SAR
			w.put(32, 1<<16|1)  // sar_width, sar_height
			w.put(1, 1)         // overscan_info_present_flag
			w.put(1, 0)         // overscan_appropriate_flag
			w.put(1, 1)         // video_signal_type_present_flag
			w.put(4, 0b1010)    // video_format, video_full_range_flag
			w.put(1, 1)         // colour_description_present_flag
			w.put(24, 0x010101) // colour description
			w.put(1, 1)         // chroma_loc_info_present_flag
			w.ue(0)             // top field
			w.ue(0)             // bottom field
		} else {
			w.put(4, 0) // aspect, overscan, video signal, chroma loc absent
		}
		w.put(1, 1)      // timing_info_present_flag
		w.put(32, units) // num_units_in_tick
		w.put(32, scale) // time_scale
		w.put(1, 1)      // fixed_frame_rate_flag
		w.put(5, 0)      // nal/vcl hrd, pic_struct, bitstream restriction absent
	}
}

func TestParseSPSFramerate(t *testing.T) {
	tests := map[string]struct {
		sps    []byte
		want   int64
		wantOK bool
	}{
		"30 fps":                       {sps: testSPS(timing(1, 60, false)), want: 30, wantOK: true},
		"29.97 fps rounds to 30":       {sps: testSPS(timing(1001, 60_000, false)), want: 30, wantOK: true},
		"59.94 fps rounds to 60":       {sps: testSPS(timing(1001, 120_000, false)), want: 60, wantOK: true},
		"25 fps after every VUI field": {sps: testSPS(timing(1, 50, true)), want: 25, wantOK: true},
		"no VUI":                       {sps: testSPS(nil)},
		"VUI without timing":           {sps: testSPS(func(w *spsWriter) { w.put(5, 0) })},
		"a zero tick":                  {sps: testSPS(timing(0, 60, false))},
		"past 1000 fps":                {sps: testSPS(timing(1, 4000, false)), want: 2000},
		"too short to parse":           {sps: []byte{0x67, 66}},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			got, ok := parseSPSFramerate(tt.sps)
			assert.Equal(t, tt.wantOK, ok)
			if tt.wantOK || tt.want != 0 {
				assert.Equal(t, tt.want, got)
			}
		})
	}
}

// The SPS test fixtures carry emulation prevention bytes: a timing of 1 tick
// writes 0x00 0x00 0x00 0x01, which the NAL escapes.
func TestTestSPS_HasEmulationPrevention(t *testing.T) {
	sps := testSPS(timing(1, 60, false))
	assert.NotEqual(t, sps, unescapeRBSP(sps), "the fixture escapes its zeros")
	width, height := parseSPSDimensions(sps)
	assert.Equal(t, 1280, width)
	assert.Equal(t, 720, height)
}

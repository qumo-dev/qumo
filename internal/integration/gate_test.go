package integration

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
)

// wellFormedObs builds a synthetic Observation that satisfies the default
// Expectations. Individual tests then mutate it to introduce a defect.
func wellFormedObs() *Observation {
	return &Observation{
		CatalogFetched: true,
		Order:          []string{"video", "audio"},
		Tracks: map[string]*TrackObs{
			"video": {
				Name:     "video",
				Role:     "video",
				Codec:    "avc1.64001f",
				InitData: "AAAA",
				Width:    1920,
				Height:   1080,
				Frames: []FrameObs{
					{PTSUS: 0, IsKeyframe: true, Bytes: 100},
					{PTSUS: 33_333, IsKeyframe: false, Bytes: 50},
					{PTSUS: 66_666, IsKeyframe: false, Bytes: 50},
				},
				GroupCount: 1,
			},
			"audio": {
				Name: "audio", Role: "audio", Codec: "mp4a.40.2", InitData: "AAAA",
				Frames: []FrameObs{{PTSUS: 0, Bytes: 10}, {PTSUS: 21_000, Bytes: 10}},
			},
		},
	}
}

func defaultExp() Expectations {
	return Expectations{
		WantVideo: true, WantAudio: true,
		VideoCodecPrefix: "avc1.", AudioCodecPrefix: "mp4a.40.2",
		Width: 1920, Height: 1080,
		MinVideoFrames: 2, MinAudioFrames: 2, MinKeyframes: 1,
		RequireInitData: true, MaxCTSWindowUS: 100_000,
	}
}

func TestEvaluate_WellFormed(t *testing.T) {
	v := Evaluate(wellFormedObs(), defaultExp())
	assert.True(t, v.Pass, "expected pass; got failures: %v", v.Failures)
}

func TestEvaluate_BFrames_PTSReorderWithinWindow(t *testing.T) {
	// Decode order: I(0), P(33k), B(16k presented earlier), B(50k).
	// PTS regresses 33k→16k (17k < 100k window) — valid B-frame reorder.
	obs := wellFormedObs()
	obs.Tracks["video"].Frames = []FrameObs{
		{PTSUS: 0, IsKeyframe: true},
		{PTSUS: 33_333},
		{PTSUS: 16_000}, // dips back 17k < window
		{PTSUS: 50_000},
	}
	v := Evaluate(obs, defaultExp())
	assert.True(t, v.Pass, "PTS reorder within window should pass; got: %v", v.Failures)
}

func TestEvaluate_NilObservation(t *testing.T) {
	v := Evaluate(nil, defaultExp())
	assert.False(t, v.Pass)
	assert.Contains(t, v.String(), "nil observation")
}

func TestEvaluate_Defects(t *testing.T) {
	tests := map[string]struct {
		defect  func(obs *Observation)
		failure string
	}{
		"catalog not fetched": {
			defect:  func(obs *Observation) { obs.CatalogFetched = false },
			failure: "catalog not fetched",
		},
		"video track missing": {
			defect:  func(obs *Observation) { delete(obs.Tracks, "video") },
			failure: "video track missing",
		},
		"wrong codec prefix": {
			defect:  func(obs *Observation) { obs.Tracks["video"].Codec = "avc3.64001f" }, // Annex-B marker, not avc1
			failure: "does not have prefix",
		},
		"missing initData": {
			defect:  func(obs *Observation) { obs.Tracks["video"].InitData = "" },
			failure: "no initData",
		},
		"wrong dimensions": {
			defect:  func(obs *Observation) { obs.Tracks["video"].Width = 1280 },
			failure: "width 1280 != expected 1920",
		},
		"too few frames": {
			defect:  func(obs *Observation) { obs.Tracks["audio"].Frames = obs.Tracks["audio"].Frames[:1] },
			failure: "frame count 1 < minimum 2",
		},
		"no keyframe": {
			defect: func(obs *Observation) {
				for i := range obs.Tracks["video"].Frames {
					obs.Tracks["video"].Frames[i].IsKeyframe = false
				}
			},
			failure: "keyframe count 0 < minimum 1",
		},
		"track read error": {
			defect:  func(obs *Observation) { obs.Tracks["video"].ReadError = errors.New("sentinel") },
			failure: "video track read error",
		},
		"PTS regression beyond the CTS window": {
			defect: func(obs *Observation) {
				obs.Tracks["video"].Frames = []FrameObs{
					{PTSUS: 0, IsKeyframe: true},
					{PTSUS: 500_000}, // huge forward jump is fine...
					{PTSUS: 100},     // ...but a 499.9k regression exceeds the 100k window.
				}
			},
			failure: "PTS regressed beyond CTS window",
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			obs := wellFormedObs()
			tt.defect(obs)

			v := Evaluate(obs, defaultExp())

			assert.False(t, v.Pass)
			assert.Contains(t, v.String(), tt.failure)
		})
	}
}

func TestTrackObs_KeyframeCount(t *testing.T) {
	tr := &TrackObs{Frames: []FrameObs{{IsKeyframe: true}, {}, {IsKeyframe: true}}}
	assert.Equal(t, 2, tr.KeyframeCount())
}

func TestExpectations_TrackNames(t *testing.T) {
	tests := map[string]struct {
		exp      Expectations
		expected []string
	}{
		"video and audio": {exp: Expectations{WantVideo: true, WantAudio: true}, expected: []string{"video", "audio"}},
		"video only":      {exp: Expectations{WantVideo: true}, expected: []string{"video"}},
		"audio only":      {exp: Expectations{WantAudio: true}, expected: []string{"audio"}},
		"none":            {exp: Expectations{}, expected: nil},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tt.expected, tt.exp.TrackNames())
		})
	}
}

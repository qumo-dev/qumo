package meter

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFromEnv(t *testing.T) {
	tests := map[string]struct {
		usageURL, keys string
		wantReporter   bool
		wantErr        string
	}{
		"no usage URL: no reports":      {keys: "keys.json"},
		"a usage URL and a key set":     {usageURL: "https://usage.example/records", keys: "keys.json", wantReporter: true},
		"a usage URL without key set":   {usageURL: "https://usage.example/records", wantErr: "QUMO_USAGE_URL needs QUMO_AUTH_KEYS"},
		"a usage URL the meter refuses": {usageURL: "http://usage.example/records", keys: "keys.json", wantErr: "QUMO_USAGE_URL"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Setenv("QUMO_USAGE_URL", tt.usageURL)
			t.Setenv("QUMO_AUTH_KEYS", tt.keys)
			t.Setenv("QUMO_RELAY_TOKEN", "t")

			r, err := FromEnv("test")

			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				assert.Contains(t, err.Error(), "test:", "the error names the server")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantReporter, r != nil)
		})
	}
}

// Start runs the reporter until stopped, and stopping sends what is left
// once more before it returns.
func TestReporter_Start(t *testing.T) {
	sink := &fakeSink{}
	r := newTestReporter(t, sink)
	stop := r.Start()
	r.Open("s1", "k1")

	stop()

	require.Len(t, sink.received(), 1, "the last send happens before stop returns")
	assert.Equal(t, []string{"session_open s1"}, summary(sink.received()[0]))
}

// A nil reporter starts nothing, and its stop returns at once.
func TestReporter_Start_Nil(t *testing.T) {
	var r *Reporter

	assert.NotPanics(t, func() { r.Start()() })
}

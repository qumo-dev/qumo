package hls

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// writeOriginSecrets writes secrets to a file and returns its path.
func writeOriginSecrets(tb testing.TB, secrets string) string {
	tb.Helper()
	file := filepath.Join(tb.TempDir(), "origin")
	require.NoError(tb, os.WriteFile(file, []byte(secrets), 0o600))
	return file
}

// Only a request carrying one of the secrets reaches the egress: a viewer
// who finds the origin can't skip the CDN's token checks.
func TestOriginCheck_Wrap(t *testing.T) {
	file := writeOriginSecrets(t, "old-secret\n\n  new-secret  \n")
	t.Setenv("HLS_ORIGIN_HEADER", "x-origin-auth")
	t.Setenv("HLS_ORIGIN_SECRET_FILE", file)
	o, err := originCheckFromEnv(t.Context())
	require.NoError(t, err)
	h := o.wrap(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	tests := map[string]struct {
		value      string
		wantStatus int
	}{
		"the current secret":  {value: "new-secret", wantStatus: http.StatusOK},
		"the previous secret": {value: "old-secret", wantStatus: http.StatusOK},
		"no header":           {wantStatus: http.StatusForbidden},
		"another value":       {value: "new-secre", wantStatus: http.StatusForbidden},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/live/cam1/master.m3u8", nil)
			if tt.value != "" {
				r.Header.Set("X-Origin-Auth", tt.value)
			}
			w := httptest.NewRecorder()

			h.ServeHTTP(w, r)

			assert.Equal(t, tt.wantStatus, w.Code)
			if tt.wantStatus == http.StatusForbidden {
				assert.Equal(t, "no-store", w.Header().Get("Cache-Control"), "a CDN does not cache the refusal")
			}
		})
	}
}

// A secret written to the file is taken up without a restart, and a file
// that can't be read keeps the secrets it held.
func TestOriginCheck_Load(t *testing.T) {
	file := writeOriginSecrets(t, "first\n")
	o := &originCheck{file: file}
	require.NoError(t, o.load())

	require.NoError(t, os.WriteFile(file, []byte("second\n"), 0o600))
	require.NoError(t, o.load())
	assert.True(t, o.allows("second"))
	assert.False(t, o.allows("first"))

	require.NoError(t, os.WriteFile(file, []byte("\n"), 0o600))
	assert.Error(t, o.load())
	require.NoError(t, os.Remove(file))
	assert.Error(t, o.load())
	assert.True(t, o.allows("second"), "the secrets held are kept")
}

func TestOriginCheckFromEnv(t *testing.T) {
	file := writeOriginSecrets(t, "secret\n")
	tests := map[string]struct {
		header, file string
		wantCheck    bool
		wantErr      bool
	}{
		"off":            {},
		"both":           {header: "X-Origin-Auth", file: file, wantCheck: true},
		"a header alone": {header: "X-Origin-Auth", wantErr: true},
		"a file alone":   {file: file, wantErr: true},
		"no file":        {header: "X-Origin-Auth", file: filepath.Join(t.TempDir(), "missing"), wantErr: true},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Setenv("HLS_ORIGIN_HEADER", tt.header)
			t.Setenv("HLS_ORIGIN_SECRET_FILE", tt.file)

			o, err := originCheckFromEnv(t.Context())

			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantCheck, o != nil)
		})
	}
}

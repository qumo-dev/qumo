package relay

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/qumo-dev/gomoqt/moqt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStatusHandler_ServeHTTP(t *testing.T) {
	h := newStatusHandler()

	t.Run("GET", func(t *testing.T) {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/health", nil))

		assert.Equal(t, http.StatusOK, w.Code)
		var resp map[string]any
		require.NoError(t, json.NewDecoder(w.Body).Decode(&resp))
		assert.Equal(t, true, resp["live"])
		assert.Equal(t, true, resp["ready"])
		assert.NotEmpty(t, resp["uptime"])
		assert.NotContains(t, resp, "active_connections", "active_connections should not appear in /health response")
	})

	t.Run("HEAD", func(t *testing.T) {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodHead, "/health", nil))

		assert.Equal(t, http.StatusOK, w.Code)
		assert.Zero(t, w.Body.Len(), "expected empty body for HEAD request")
	})

	t.Run("POST", func(t *testing.T) {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/health", nil))

		assert.Equal(t, http.StatusMethodNotAllowed, w.Code)
	})
}

func TestStatusHandler_OverlayStatus(t *testing.T) {
	h := newStatusHandler()
	h.server = &Server{
		pathStatus: map[moqt.BroadcastPath]overlayPathStatus{
			moqt.BroadcastPath("live/camera1"): {
				Path:       "live/camera1",
				Active:     true,
				Hops:       2,
				RTTMs:      42,
				BitrateBps: 3000000,
				Source:     "10.0.0.10:4433",
			},
		},
	}

	req := httptest.NewRequest(http.MethodGet, "/routes", nil)
	w := httptest.NewRecorder()
	h.ServeStatus(w, req)

	require.Equal(t, http.StatusOK, w.Code)
	var resp overlayStatus
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.Len(t, resp.Paths, 1)
	assert.Equal(t, "live/camera1", resp.Paths[0].Path)
	assert.Equal(t, 2, resp.Paths[0].Hops)
	assert.Equal(t, int64(42), resp.Paths[0].RTTMs)
	assert.Equal(t, uint64(3000000), resp.Paths[0].BitrateBps)
	assert.Equal(t, "10.0.0.10:4433", resp.Paths[0].Source)
}

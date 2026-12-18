package relay

import (
	"context"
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

// healthOf is what GET /health answers for s: the status code and body.
func healthOf(tb testing.TB, s *Server) (int, map[string]any) {
	tb.Helper()
	w := httptest.NewRecorder()
	s.ServeHealth(w, httptest.NewRequest(http.MethodGet, "/health", nil))
	var body map[string]any
	require.NoError(tb, json.NewDecoder(w.Body).Decode(&body))
	return w.Code, body
}

// GET /health is a readiness check: 200 while the relay can admit a new
// client session, 503 with the reason while it cannot.
func TestServer_ServeHealth(t *testing.T) {
	tests := map[string]struct {
		keys         *fakeKeySet // nil: auth off
		shuttingDown bool
		wantCode     int
		wantStatus   string
	}{
		"auth off":                        {wantCode: http.StatusOK, wantStatus: "ok"},
		"a fresh key set":                 {keys: &fakeKeySet{admits: true}, wantCode: http.StatusOK, wantStatus: "ok"},
		"no fresh key set":                {keys: &fakeKeySet{}, wantCode: http.StatusServiceUnavailable, wantStatus: "no fresh key set"},
		"shutting down":                   {shuttingDown: true, wantCode: http.StatusServiceUnavailable, wantStatus: "draining"},
		"shutting down with a fresh set":  {keys: &fakeKeySet{admits: true}, shuttingDown: true, wantCode: http.StatusServiceUnavailable, wantStatus: "draining"},
		"shutting down with no fresh set": {keys: &fakeKeySet{}, shuttingDown: true, wantCode: http.StatusServiceUnavailable, wantStatus: "draining"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			s := &Server{MOQServer: &moqt.Server{}}
			t.Cleanup(func() { assert.NoError(t, s.Close()) })
			if tt.keys != nil {
				s.AdmitsNewSessions = tt.keys.admitsNewSessions
			}
			s.shuttingDown.Store(tt.shuttingDown)

			code, body := healthOf(t, s)

			assert.Equal(t, tt.wantCode, code)
			assert.Equal(t, tt.wantStatus, body["status"])
			assert.Equal(t, tt.wantCode == http.StatusOK, body["ready"])
			assert.Equal(t, true, body["live"], "a process that answers is live")
		})
	}
}

// A HEAD gets the same status as a GET, with no body.
func TestServer_ServeHealth_Head(t *testing.T) {
	s := &Server{MOQServer: &moqt.Server{}, AdmitsNewSessions: (&fakeKeySet{}).admitsNewSessions}
	t.Cleanup(func() { assert.NoError(t, s.Close()) })
	w := httptest.NewRecorder()

	s.ServeHealth(w, httptest.NewRequest(http.MethodHead, "/health", nil))

	assert.Equal(t, http.StatusServiceUnavailable, w.Code)
	assert.Zero(t, w.Body.Len())
}

// The answer follows the key set: not ready until it loads, ready while it
// is fresh, and not ready again once it goes stale.
func TestServer_ServeHealth_FollowsTheKeySet(t *testing.T) {
	keys := &fakeKeySet{}
	s := &Server{MOQServer: &moqt.Server{}, AdmitsNewSessions: keys.admitsNewSessions}
	t.Cleanup(func() { assert.NoError(t, s.Close()) })

	code, _ := healthOf(t, s)
	assert.Equal(t, http.StatusServiceUnavailable, code, "no key set yet")
	keys.admits = true
	code, _ = healthOf(t, s)
	assert.Equal(t, http.StatusOK, code, "the key set loaded")
	keys.admits = false
	code, _ = healthOf(t, s)
	assert.Equal(t, http.StatusServiceUnavailable, code, "the key set went stale")
}

// A full relay is still ready: it admits up to its ceiling, and says it is
// full in qumo_relay_full, not in /health.
func TestServer_ServeHealth_FullIsReady(t *testing.T) {
	s := &Server{MOQServer: &moqt.Server{}}
	t.Cleanup(func() { assert.NoError(t, s.Close()) })
	s.init()
	s.load.full.Store(true)

	code, body := healthOf(t, s)

	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, "ok", body["status"])
}

// From the moment shutdown starts the relay is not ready, whichever way it
// stops; /routes says so too.
func TestServer_ServeHealth_DrainingFromShutdown(t *testing.T) {
	tests := map[string]struct {
		stop func(*Server) error
	}{
		"Shutdown": {stop: func(s *Server) error { return s.Shutdown(context.Background()) }},
		"Close":    {stop: func(s *Server) error { return s.Close() }},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			s := &Server{MOQServer: &moqt.Server{}}
			s.init()
			code, _ := healthOf(t, s)
			require.Equal(t, http.StatusOK, code)

			require.NoError(t, tt.stop(s))

			code, body := healthOf(t, s)
			assert.Equal(t, http.StatusServiceUnavailable, code)
			assert.Equal(t, "draining", body["status"])
			assert.False(t, s.statusHandler.Overlay().Ready)
		})
	}
}

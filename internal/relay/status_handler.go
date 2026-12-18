package relay

import (
	"encoding/json"
	"net/http"
	"sort"
	"time"
)

// overlayPathStatus is the deploy-facing snapshot of one active broadcast path.
type overlayPathStatus struct {
	Path        string    `json:"path"`
	Active      bool      `json:"active"`
	AnnouncedAt time.Time `json:"announced_at"`
	Hops        int       `json:"hops"`
	RTTMs       int64     `json:"rtt_ms,omitempty"`
	BitrateBps  uint64    `json:"bitrate_bps"`
	Source      string    `json:"source,omitempty"`
	LastUpdated time.Time `json:"last_updated"`
	handler     *relayHandler
}

// overlayStatus is a structured JSON snapshot for placement and route visibility.
type overlayStatus struct {
	Timestamp time.Time           `json:"timestamp"`
	Uptime    string              `json:"uptime"`
	Live      bool                `json:"live"`
	Ready     bool                `json:"ready"`
	Paths     []overlayPathStatus `json:"paths"`
}

// statusHandler manages health check state
type statusHandler struct {
	startTime time.Time
	server    *Server
}

// newStatusHandler creates a new health checker
func newStatusHandler() *statusHandler {
	return &statusHandler{
		startTime: time.Now(),
	}
}

// ready is whether the relay can admit a new client session, and why not
// (Server.readiness); without a server, it can.
func (h *statusHandler) ready() (bool, string) {
	if h.server == nil {
		return true, readyOK
	}
	return h.server.readiness()
}

// ServeHTTP answers the health check: 200 while the relay is ready, 503
// while it is not, with the reason as status ("ok", "draining", "no fresh
// key set"). live is true whenever the process answers.
func (h *statusHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}

	ready, status := h.ready()
	code := http.StatusOK
	if !ready {
		code = http.StatusServiceUnavailable
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	if r.Method == http.MethodHead {
		return
	}

	_ = json.NewEncoder(w).Encode(map[string]any{
		"status":    status,
		"timestamp": time.Now(),
		"uptime":    time.Since(h.startTime).String(),
		"live":      true,
		"ready":     ready,
	})
}

// ServeStatus exposes the current overlay snapshot to deploy tooling.
func (h *statusHandler) ServeStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}

	_ = json.NewEncoder(w).Encode(h.Overlay())
}

// Overlay builds a deploy-oriented snapshot of the active relay overlay.
func (h *statusHandler) Overlay() overlayStatus {
	ready, _ := h.ready()
	resp := overlayStatus{
		Timestamp: time.Now(),
		Uptime:    time.Since(h.startTime).String(),
		Live:      true,
		Ready:     ready,
	}
	if h.server == nil {
		return resp
	}
	paths := h.server.overlaySnapshot()
	resp.Paths = paths
	return resp
}

func (s *Server) overlaySnapshot() []overlayPathStatus {
	if s == nil {
		return nil
	}
	if s.pathStatus == nil {
		return nil
	}

	s.pathStatusMu.Lock()
	defer s.pathStatusMu.Unlock()

	items := make([]overlayPathStatus, 0, len(s.pathStatus))
	for _, status := range s.pathStatus {
		items = append(items, status)
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Path < items[j].Path })
	return items
}

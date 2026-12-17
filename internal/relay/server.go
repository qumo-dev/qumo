package relay

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/qumo-dev/gomoqt/moqt"
	"github.com/qumo-dev/qumo/internal/auth"
	"github.com/qumo-dev/qumo/internal/cors"
	"github.com/qumo-dev/qumo/internal/meter"
)

type Server struct {
	// MOQServer is the underlying MoQT server. The caller is responsible for
	// setting Addr, TLSConfig (must include all accepted ALPNs, e.g. ["h3", "moqt"]),
	// QUICConfig, and WebTransportServer. Handler and TrackMux are wired by init().
	MOQServer *moqt.Server
	// MOQDialer is used for outbound peer connections. The caller must set
	// TLSConfig with NextProtos: []string{moqt.NextProtoMOQ} only, so that
	// ALPN negotiation does not accidentally select "h3". The relay command
	// sets one that also names PeeringName and asks its certificate
	// reloader (cert_reload.go) for the peer certificate and CA at each
	// handshake, so that renewed ones take effect without a restart.
	// (*PeerTrust).DialerTLS gives the same configuration for one fixed
	// PeerTrust, which does not follow reloads. The relay dials with a copy
	// whose CheckRedirect follows no redirect.
	MOQDialer *moqt.Dialer
	// PeerCertificate returns this relay's own peer certificate (DER), the
	// one it holds at the time, or nil without a peer identity; nil itself
	// for none. A dialed peer that presents it is this relay
	// itself, reached through a name in Config.Peers that resolves to it
	// too: that session is dropped and not retried. So is a session with another relay holding the same
	// certificate, which nothing tells apart from this one: every relay
	// needs a peer certificate of its own.
	PeerCertificate func() []byte
	Config          *Config
	TrackMux        *moqt.TrackMux

	// AllowedOrigins is the list of WebTransport origins the browser-facing
	// handler accepts (CSWT mitigation). nil/empty = same-origin only (secure
	// default); "*" allows any. Populated from CORS_ALLOWED_ORIGINS by the
	// relay command. See internal/cors.
	AllowedOrigins []string

	// Authorize decides whether a client session may start, and returns its
	// grant (admit.go). The relay command sets it to the Verifier's
	// (QUMO_AUTH_KEYS), or, with auth off, to a function that admits every
	// session unchecked. Other code in this module that builds a
	// Server, such as the black-box tests in internal/integration, supplies
	// its own. A nil grant with a nil error admits the session unchecked;
	// an auth.RefusedError refuses it with its status; any other error
	// refuses it as unavailable.
	//
	// A nil Authorize refuses every client session and logs why: a Server
	// never runs open by omission. Relay peers (peer_trust.go) are never
	// asked.
	Authorize func(ctx context.Context, req auth.Request) (*auth.Grant, error)

	// End, when set, is told the end of a checked session, with its final
	// byte totals. The relay records the end itself (Meter); nil sends it
	// nowhere else. It is called after the session has closed, so it can't
	// hold a session open.
	End func(ctx context.Context, req auth.Request) error

	// Tickets verifies the tickets client sessions present on Auth Streams
	// (admit.go): the Verifier's Ticket. Nil refuses every ticket with
	// NOT_SUPPORTED, as with auth off.
	Tickets TicketVerifier

	// AdmitsNewSessions, when set, reports whether the relay's credentials
	// can admit a new client session at all: the Verifier's, false while it
	// has no key set fresh enough. GET /health answers 503 while it is
	// false (readiness). Nil: auth off, nothing to wait for.
	AdmitsNewSessions func() bool

	// shuttingDown is set once Shutdown or Close starts, before the
	// sessions are sent GOAWAY: GET /health answers 503 from then on.
	shuttingDown atomic.Bool

	// Meter, when set, receives session usage records (QUMO_USAGE_URL). Nil
	// reports no usage.
	Meter *meter.Reporter

	// usage tracks session byte totals and reports them through Meter; nil
	// when Meter is nil.
	usage *usageReporter

	// AuthDeadline is how long a session that connected with no credential
	// may hold no grant that grants something before it is closed. Zero or
	// less is 10 s.
	AuthDeadline time.Duration

	// MaxPendingAnonymous is how many sessions that connected with no
	// credential and hold no grant yet may be open at once; past it another
	// is refused as unavailable. Zero or less is 1024.
	MaxPendingAnonymous int

	// pendingAnonymous counts the sessions MaxPendingAnonymous bounds.
	pendingAnonymous atomic.Int64

	// framePool recycles frame buffers for track distributors; sized from Config.FrameCapacity in init() (falling back to
	// DefaultFramePool when unset, so a minimally-constructed Server still works).
	framePool *FramePool

	webtransportHandler *moqt.WebTransportHandler
	// websocketHandler serves MoQ over QMux on WebSocket. It is nil unless
	// Config.WebSocket is set.
	websocketHandler *moqt.WebSocketHandler
	statusHandler    *statusHandler
	initOnce         sync.Once

	// sampler is the single server-wide stats sampler. It replaces the former
	// per-connection, per-session, and per-track poller goroutines with one
	// registry-sweeping loop, eliminating their GC stack-scan cost at high
	// fan-out. Created and started in init(); stopped by samplerCancel.
	sampler       *statsSampler
	samplerCancel context.CancelFunc

	// load is what the relay knows of its own load, against
	// Config.MaxEgressKbps, Config.MaxCPUPercent and Config.MaxMemoryPercent:
	// whether it is full, and whether a new client session is refused
	// (load.go). Created and started with the sampler.
	load *loadMonitor

	// sessionEnds counts checked sessions whose end report hasn't been sent
	// yet (waitSessionEnds).
	sessionEnds pendingCount

	// connectedMu guards connected, which tracks peer addresses already dialing
	// or connected to prevent duplicate maintainPeer goroutines.
	connectedMu sync.Mutex
	connected   map[string]struct{}
	// peerSessions holds the dialed addresses this relay has a session to
	// right now, a subset of connected; also guarded by connectedMu.
	peerSessions map[string]struct{}

	// resolver resolves the names among Config.Peers (peer_resolve.go);
	// nil is net.DefaultResolver.
	resolver peerResolver

	// routeMu guards alternates: per-BroadcastPath route-election losers that
	// are retained (not cancelled) so they can be promoted if the active route's
	// announcement ends. See retainRoute / promoteAlternate.
	routeMu    sync.Mutex
	alternates map[moqt.BroadcastPath]*alternate

	// pathStatusMu guards pathStatus, the deploy-facing snapshot of active
	// broadcast paths and their route metrics.
	pathStatusMu sync.Mutex
	pathStatus   map[moqt.BroadcastPath]overlayPathStatus
}

// Why a relay is not ready, as GET /health says it.
const (
	readyOK         = "ok"
	readyDraining   = "draining"
	readyNoFreshKey = "no fresh key set"
)

// readiness is whether the relay can admit a new client session now, and
// why not: it is shutting down (draining), or auth is on and its key set
// is not fresh enough. Being full is not a reason: a full relay admits up
// to its ceiling, and says it is full in qumo_relay_full.
func (s *Server) readiness() (ready bool, status string) {
	switch {
	case s.shuttingDown.Load():
		return false, readyDraining
	case s.AdmitsNewSessions != nil && !s.AdmitsNewSessions():
		return false, readyNoFreshKey
	}
	return true, readyOK
}

// ServeHealth answers GET /health: a readiness check, 200 while the relay
// can admit a new client session and 503 while it cannot (readiness).
func (s *Server) ServeHealth(w http.ResponseWriter, r *http.Request) {
	s.init()
	if s.statusHandler == nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	s.statusHandler.ServeHTTP(w, r)
}

func (s *Server) ServeStatus(w http.ResponseWriter, r *http.Request) {
	s.init()
	if s.statusHandler == nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	s.statusHandler.ServeStatus(w, r)
}

// HandleWebTransport admits a WebTransport upgrade before it happens: a
// refused client gets the HTTP status (401 or 403, or 503 when it can't be
// checked), and an admitted one carries its grant into the session through
// the request context. Only an upgrade (an extended CONNECT) is checked;
// any other request falls through to the
// WebTransport handler, which answers it without a session.
//
// With Config.WebSocket set it takes WebSocket upgrades too, on the same
// paths and through the same admission: the transport is the only
// difference between the two kinds of session.
func (s *Server) HandleWebTransport(w http.ResponseWriter, r *http.Request) {
	s.init()
	if s.webtransportHandler == nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	// A WebSocket upgrade that does not offer the subprotocol is not one
	// the relay takes: it goes on like any request that is no upgrade.
	if s.websocketHandler != nil && s.websocketHandler.Accepts(r) {
		s.handleWebSocket(w, r)
		return
	}
	// A request gomoqt won't upgrade goes straight to it, unasked: not an
	// extended CONNECT, or an Origin it refuses. Checking it first would
	// count a session that never starts.
	if r.Method != http.MethodConnect || !s.webtransportHandler.CheckOrigin(r) {
		s.webtransportHandler.ServeHTTP(w, r)
		return
	}
	req := s.upgradeRequest(r, auth.TransportWebTransport)
	g, release, err := s.admitClient(r.Context(), req)
	if errors.Is(err, errFull) {
		refuseFull(w)
		return
	}
	if err != nil {
		w.WriteHeader(auth.RefusalStatus(err))
		return
	}
	// The session is served within serveUpgrade, so it holds its place
	// until it ends.
	defer release()
	s.serveUpgrade(w, r, s.webtransportHandler, g, req)
}

// HandleWebSocket serves WebSocket upgrades alone, admitted as
// HandleWebTransport admits them. It is for a listener that is there for
// them only, where a WebTransport upgrade could never succeed. Anything
// else gets 426.
func (s *Server) HandleWebSocket(w http.ResponseWriter, r *http.Request) {
	s.init()
	if s.websocketHandler == nil || !s.websocketHandler.Accepts(r) {
		http.Error(w, "a WebSocket upgrade offering "+moqt.NextProtoQMux+" is required", http.StatusUpgradeRequired)
		return
	}
	s.handleWebSocket(w, r)
}

// handleWebSocket admits a WebSocket upgrade the handler accepts, and
// serves its session.
func (s *Server) handleWebSocket(w http.ResponseWriter, r *http.Request) {
	h := s.websocketHandler
	// An upgrade gomoqt would refuse is answered here, unasked: checking
	// it first would count a session that never starts.
	if !h.CheckOrigin(r) {
		http.Error(w, "origin not allowed", http.StatusForbidden)
		return
	}
	req := s.upgradeRequest(r, auth.TransportWebSocket)
	g, release, err := s.admitClient(r.Context(), req)
	if errors.Is(err, errFull) {
		// A full relay is, to the client, like one it cannot reach: it
		// moves to its next relay either way, so the page need not tell
		// the two apart. It is refused before the upgrade, as a
		// WebTransport session is, and takes no session.
		refuseFull(w)
		return
	}
	if err != nil {
		// A browser hides the status of a failed WebSocket handshake from
		// the page, which could then not tell a refusal from a relay it
		// cannot reach, and would retry. So the upgrade goes through and
		// Relay closes the session with the reason, as relayPeer closes a
		// refused native-QUIC session.
		a := decidedAdmission(refusedGrant, req)
		a.refusal = refusalReason(err)
		h.ServeHTTP(w, r.WithContext(withAdmission(r.Context(), a)))
		return
	}
	defer release()
	s.serveUpgrade(w, r, h, g, req)
}

// refuseFull answers a client session refused at the relay's ceiling,
// before it is upgraded: 503 with Retry-After, which is HTTP's "overloaded,
// retry after this long" (RFC 9110, sections 15.6.4 and 10.2.3). A
// WebTransport upgrade is an extended CONNECT; a WebSocket upgrade may be
// answered with any status but 101 (RFC 6455, section 4.2.2). A browser
// shows the page neither the status nor the header, only a session that
// did not open; a client with another relay tries it.
func refuseFull(w http.ResponseWriter) {
	w.Header().Set("Retry-After", retryAfter(fullRetryAfter))
	w.WriteHeader(http.StatusServiceUnavailable)
}

// serveUpgrade hands a request admitted with g to upgrader, with its
// admission.
func (s *Server) serveUpgrade(w http.ResponseWriter, r *http.Request, upgrader http.Handler, g *auth.Grant, req auth.Request) {
	a := decidedAdmission(g, req)
	a.client = upgradeClientOf(r, req.Transport)
	if g != nil && g.Anonymous() {
		a.countPending(&s.pendingAnonymous)
		defer a.unwatch()
	}
	upgrader.ServeHTTP(w, r.WithContext(withAdmission(r.Context(), a)))
	// gomoqt serves the session within ServeHTTP. If the upgrade failed
	// anyway, no session ran and none will report its end: report it here,
	// so the session counted at connect is closed.
	if g != nil && !a.served.Load() {
		s.sessionEnds.add()
		s.reportEnd(r.Context(), req, moqt.SessionStats{}, endUpgradeFailed)
		s.sessionEnds.done()
	}
}

func (s *Server) init() {
	s.initOnce.Do(func() {
		// Single server-wide stats sampler. Started here (once) and stopped in
		// Close/Shutdown via samplerCancel. Uses a Background-derived context
		// because the relay has no server-lifetime context of its own; the
		// cancel is the sole stop signal.
		s.sampler = &statsSampler{}
		samplerCtx, cancel := context.WithCancel(context.Background())
		s.samplerCancel = cancel
		go s.sampler.run(samplerCtx)

		var maxEgress, maxCPU, maxMemory int64
		if s.Config != nil {
			maxEgress, maxCPU, maxMemory = s.Config.MaxEgressKbps, s.Config.MaxCPUPercent, s.Config.MaxMemoryPercent
		}
		s.load = newLoadMonitor(maxEgress, maxCPU, maxMemory)
		s.load.exportWatermarks(metricLoadWatermark)
		go s.load.run(samplerCtx)
		if s.Meter != nil {
			s.usage = newUsageReporter(s.Meter)
			go s.usage.runForget(samplerCtx)
		}

		if s.TrackMux == nil {
			s.TrackMux = moqt.NewTrackMux(0)
		}

		if s.statusHandler == nil {
			s.statusHandler = newStatusHandler()
		}
		s.statusHandler.server = s
		if s.pathStatus == nil {
			s.pathStatus = make(map[moqt.BroadcastPath]overlayPathStatus)
		}

		// A relay does not follow a publisher's redirect: it hands it to its
		// own subscriber, on whose session the target is found (see
		// relayHandler.ServeTrack). Every session it accepts or dials stops.
		if s.MOQServer.CheckRedirect != nil {
			slog.Warn("relay.Server: overriding MOQServer.CheckRedirect set by caller")
		}
		s.MOQServer.CheckRedirect = StopRedirect
		if s.MOQDialer != nil {
			if s.MOQDialer.CheckRedirect != nil {
				slog.Warn("relay.Server: overriding MOQDialer.CheckRedirect set by caller")
			}
			// A copy, so a Dialer the caller shares keeps following redirects.
			dialer := *s.MOQDialer
			dialer.CheckRedirect = StopRedirect
			s.MOQDialer = &dialer
		}

		// Wire relay-specific fields into the caller-provided MoQServer.
		if s.MOQServer.Handler != nil {
			slog.Warn("relay.Server: overriding MOQServer.Handler set by caller")
		}
		// Native QUIC sessions (ALPN "moqt") are relay peers when trusted, and
		// admitted like clients otherwise. WebTransport sessions (ALPN "h3") are
		// clients, admitted at the upgrade (HandleWebTransport).
		s.MOQServer.Handler = moqt.HandleFunc(s.relayPeer)
		if s.MOQServer.TrackMux != nil {
			slog.Warn("relay.Server: overriding MOQServer.TrackMux set by caller")
		}
		s.MOQServer.TrackMux = s.TrackMux
		// Every session's requests are held to what its credentials grant:
		// a relay peer's and, with auth off, every session's grant everything.
		s.MOQServer.AuthHandler = moqt.AuthHandlerFunc(s.ServeAuth)

		s.webtransportHandler = &moqt.WebTransportHandler{
			TrackMux:      s.TrackMux,
			Handler:       moqt.HandleFunc(s.Relay),
			AuthHandler:   moqt.AuthHandlerFunc(s.ServeAuth),
			CheckRedirect: StopRedirect,
			Logger:        s.MOQServer.Logger,
			CheckOrigin:   cors.NewChecker(s.AllowedOrigins),
		}

		if s.Config != nil && s.Config.WebSocket {
			// Server ties the sessions to MOQServer's Shutdown and Close,
			// so they get the GOAWAY a WebTransport session gets.
			s.websocketHandler = &moqt.WebSocketHandler{
				TrackMux:      s.TrackMux,
				Handler:       moqt.HandleFunc(s.Relay),
				AuthHandler:   moqt.AuthHandlerFunc(s.ServeAuth),
				CheckRedirect: StopRedirect,
				Logger:        s.MOQServer.Logger,
				CheckOrigin:   cors.NewChecker(s.AllowedOrigins),
				Server:        s.MOQServer,
			}
		}

		// ConnContext intercepts each accepted QUIC connection before the MOQ
		// handshake and gives its session a pending admission. For native
		// QUIC connections the underlying type satisfies connStatsProvider,
		// so we launch a polling goroutine to collect connection-level stats
		// (RTT, packet loss). WebTransport connections do not satisfy the
		// interface and are silently skipped.
		s.MOQServer.ConnContext = func(ctx context.Context, conn moqt.StreamConn) context.Context {
			if provider, ok := conn.(connStatsProvider); ok {
				addr := conn.RemoteAddr().String()
				s.sampler.addConn(addr, provider)
				sampleConnStats(provider, addr) // immediate first sample
				context.AfterFunc(conn.Context(), func() { s.sampler.removeConn(addr) })
			}
			if admissionFrom(ctx) != nil {
				// A WebSocket session: admitted at its upgrade, whose
				// context this one derives from.
				return ctx
			}
			// relayPeer decides the admission once the session's SETUP has
			// named its path; a subscription arriving before then waits.
			return withAdmission(ctx, pendingAdmission())
		}

		// Resolve the per-node frame pool from Config.FrameCapacity. A caller
		// that leaves it unset (≤0) reuses the package DefaultFramePool; an
		// explicit value mints a right-sized pool shared across tracks.
		if s.framePool == nil {
			s.framePool = resolveFramePool(s.Config)
		}

		s.connectedMu.Lock()
		if s.connected == nil {
			s.connected = make(map[string]struct{})
		}
		s.connectedMu.Unlock()

		if s.alternates == nil {
			s.alternates = make(map[moqt.BroadcastPath]*alternate)
		}
	})
}

// resolveFramePool selects the per-node frame pool: a dedicated pool sized by
// cfg.FrameCapacity when set (>0), otherwise the shared DefaultFramePool. nil
// cfg is treated as unset so a minimally-constructed Server still works.
func resolveFramePool(cfg *Config) *FramePool {
	if cfg != nil && cfg.FrameCapacity > 0 {
		return NewFramePool(cfg.FrameCapacity)
	}
	return DefaultFramePool
}

func (s *Server) setPathStatus(path moqt.BroadcastPath, stats RouteStats, source string, handler *relayHandler) {
	if s == nil {
		return
	}
	s.pathStatusMu.Lock()
	defer s.pathStatusMu.Unlock()
	if s.pathStatus == nil {
		s.pathStatus = make(map[moqt.BroadcastPath]overlayPathStatus)
	}
	now := time.Now()
	s.pathStatus[path] = overlayPathStatus{
		Path:        path.String(),
		Active:      true,
		AnnouncedAt: now,
		Hops:        stats.Hops,
		RTTMs:       stats.RTT.Milliseconds(),
		BitrateBps:  stats.EstimatedBitrate,
		Source:      source,
		LastUpdated: now,
		handler:     handler,
	}
}

func (s *Server) clearPathStatus(path moqt.BroadcastPath, handler *relayHandler) {
	if s == nil {
		return
	}
	s.pathStatusMu.Lock()
	defer s.pathStatusMu.Unlock()
	if s.pathStatus == nil {
		return
	}
	if current, ok := s.pathStatus[path]; ok && current.handler == handler {
		delete(s.pathStatus, path)
	}
}

// ListenAndServe starts the relay server.
func (s *Server) ListenAndServe() error {
	if s.MOQServer == nil {
		panic("relay.Server: MoQServer is required")
	}
	if s.MOQDialer == nil {
		panic("relay.Server: MoQDialer is required")
	}

	s.init()

	// Start server - this will block until server closes
	return s.MOQServer.ListenAndServe()
}

func (s *Server) Close() error {
	s.shuttingDown.Store(true)
	if s.samplerCancel != nil {
		s.samplerCancel()
	}
	if s.MOQServer != nil {
		_ = s.MOQServer.Close()
	}

	return nil
}

// waitSessionEnds waits, at most d, for the end reports of sessions that
// have closed but not yet reported: a session reports its end after its
// connection closes, which can be after Shutdown returns. The relay command
// calls it before the verifier's last usage send, so those ends are in it.
func (s *Server) waitSessionEnds(d time.Duration) {
	if !s.sessionEnds.wait(d) {
		slog.Warn("relay: some sessions hadn't reported their end at shutdown", "waited", d)
	}
}

// pendingCount counts work in flight and lets a caller wait for it to reach
// zero. Unlike a sync.WaitGroup, add may race with wait: a session that
// starts while shutdown waits is simply counted.
type pendingCount struct {
	mu   sync.Mutex
	n    int
	zero chan struct{} // closed when n returns to zero
}

func (c *pendingCount) add() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.n == 0 {
		c.zero = make(chan struct{})
	}
	c.n++
}

func (c *pendingCount) done() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.n--
	if c.n == 0 {
		close(c.zero)
	}
}

// wait reports whether the count reached zero within d.
func (c *pendingCount) wait(d time.Duration) bool {
	c.mu.Lock()
	if c.n == 0 {
		c.mu.Unlock()
		return true
	}
	zero := c.zero
	c.mu.Unlock()
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-zero:
		return true
	case <-timer.C:
		return false
	}
}

func (s *Server) Shutdown(ctx context.Context) error {
	s.shuttingDown.Store(true)
	if s.samplerCancel != nil {
		s.samplerCancel()
	}
	if s.MOQServer != nil {
		return s.MOQServer.Shutdown(ctx)
	}

	return nil
}

// ConnectedPeers returns the addresses of the peers this relay has dialed
// and holds a session to, for tests. A dial that reached this relay itself,
// or that is between retries, is not among them.
func (s *Server) ConnectedPeers() []string {
	s.connectedMu.Lock()
	defer s.connectedMu.Unlock()
	return slices.Sorted(maps.Keys(s.peerSessions))
}

// setPeerSession records whether this relay holds a session to the peer it
// dialed at addr.
func (s *Server) setPeerSession(addr string, held bool) {
	s.connectedMu.Lock()
	defer s.connectedMu.Unlock()
	if !held {
		delete(s.peerSessions, addr)
		return
	}
	if s.peerSessions == nil {
		s.peerSessions = make(map[string]struct{})
	}
	s.peerSessions[addr] = struct{}{}
}

// isConnected reports whether addr is currently in the connected set.
// It is safe for concurrent use.
func (s *Server) isConnected(addr string) bool {
	s.connectedMu.Lock()
	defer s.connectedMu.Unlock()
	if s.connected == nil {
		return false
	}
	_, ok := s.connected[addr]
	return ok
}

// markConnected records addr as connected and returns true if it was not already present.
// It is safe for concurrent use.
func (s *Server) markConnected(addr string) bool {
	s.connectedMu.Lock()
	defer s.connectedMu.Unlock()
	if s.connected == nil {
		s.connected = make(map[string]struct{})
	}
	if _, ok := s.connected[addr]; ok {
		return false
	}
	s.connected[addr] = struct{}{}
	metricPeersConnected.Inc()
	return true
}

// markUnconnected removes addr from the connected set.
// It is safe for concurrent use.
func (s *Server) markUnconnected(addr string) {
	s.connectedMu.Lock()
	defer s.connectedMu.Unlock()
	if s.connected == nil {
		return
	}
	delete(s.connected, addr)
	metricPeersConnected.Dec()
	// The per-addr session RTT/bitrate series are reaped by the stats sampler
	// when the peer session deregisters (serveSession's removeSession). Deleting
	// them here as well would race the sampler's Set writes (resurrecting the
	// series), so peer-metric cleanup is left to the sampler.
}

// peerURL returns the native-QUIC ("moqt") URL for a peer given as host:port.
// Peers dial through Dialer.Dial, the only entry point gomoqt keeps after
// deprecating Dialer.DialQUIC. Resolved addresses come from net.JoinHostPort,
// so an IPv6 literal is already bracketed, as url.Parse requires.
func peerURL(addr string) string {
	return "moqt://" + addr
}

func (s *Server) maintainPeer(ctx context.Context, peer Peer) {
	var backoff = DialBackoff{Base: 1 * time.Second, Max: 30 * time.Second}

	for {
		if ctx.Err() != nil {
			return
		}

		sess, err := s.MOQDialer.Dial(ctx, peerURL(peer.Address), s.TrackMux)
		if err != nil {
			metricPeerDialAttempts.WithLabelValues(peer.Address, "error").Inc()
			metricDialRetriesTotal.WithLabelValues(peer.Address).Inc()
			slog.Warn("failed to dial peer", "address", peer.Address, "error", err,
				"retry_attempt", backoff.Attempts()+1)
			if !backoff.Wait(ctx) {
				return
			}
			continue
		}
		metricPeerDialAttempts.WithLabelValues(peer.Address, "ok").Inc()
		backoff.Reset()

		// Serve the current session, then on disconnect attempt an immediate
		// reconnect with jitter. On success, loop back to serve the new session;
		// on failure, break to the outer retry loop with exponential backoff.
		for {
			// A peer this relay dialed from its own configuration is trusted:
			// its session carries no admission, so nothing on it is checked.
			// The handshake verified the peer's certificate against the CA
			// for the peering name; the one peer it must not be is this
			// relay.
			if isSelf(sess.ConnectionState().TLS, s.ownCertificate()) {
				// Expected for a name among the peers that resolves to this
				// relay too. A relay sharing this one's certificate looks the
				// same, and would never be peered with: hence the reminder.
				slog.Info("relay: dialed peer is this relay; not dialing it again (a relay sharing this peer certificate looks the same: each needs its own)",
					"address", peer.Address)
				closeRefused(sess, moqt.NoError, "self")
				return
			}
			slog.Info("relay: peer connected", "address", peer.Address, "identity", dialedIdentity(sess.ConnectionState().TLS))
			s.setPeerSession(peer.Address, true)
			// When ctx ends (the peer left its name's answer, or the relay is
			// stopping), the session is closed without error, so the peer
			// sees a clean close and its announcements end here.
			stopClose := context.AfterFunc(ctx, func() { closePeerSession(sess, context.Cause(ctx)) })
			s.serveSession(sess)

			<-sess.Context().Done()
			stopClose()

			s.setPeerSession(peer.Address, false)
			slog.Info("peer disconnected", "address", peer.Address)

			// Attempt one immediate reconnect with a small random jitter to
			// spread out synchronized reconnects. The jitter prevents a
			// thundering herd when many peers disconnect simultaneously.
			if !jitterDelay(ctx, 100*time.Millisecond) {
				return
			}
			sess, err = s.MOQDialer.Dial(ctx, peerURL(peer.Address), s.TrackMux)
			if err != nil {
				metricPeerDialAttempts.WithLabelValues(peer.Address, "error").Inc()
				metricDialRetriesTotal.WithLabelValues(peer.Address).Inc()
				slog.Warn("failed to dial peer", "address", peer.Address, "error", err,
					"retry_attempt", backoff.Attempts()+1)
				break
			}
			metricPeerDialAttempts.WithLabelValues(peer.Address, "ok").Inc()
			backoff.Reset()
		}

		if !backoff.Wait(ctx) {
			return
		}
	}
}

// ownCertificate is PeerCertificate's answer, or nil without one.
func (s *Server) ownCertificate() []byte {
	if s.PeerCertificate == nil {
		return nil
	}
	return s.PeerCertificate()
}

// closePeerSession closes a session this relay dialed, without error, when
// it no longer peers with it: cause says why.
func closePeerSession(sess *moqt.Session, cause error) {
	reason := "peer dropped"
	if errors.Is(cause, errPeerLeft) {
		reason = "peer left"
	}
	slog.Info("relay: closing peer session", "remote", sess.RemoteAddr(), "cause", cause)
	if err := sess.CloseWithError(moqt.NoError, reason); err != nil {
		slog.Debug("relay: closing peer session failed", "remote", sess.RemoteAddr(), "error", err)
	}
}

// Relay handles inbound WebTransport and WebSocket sessions (publishers
// and browser clients), already admitted at the upgrade
// (HandleWebTransport).
func (s *Server) Relay(sess *moqt.Session) {
	a := admissionFrom(sess.Context())
	if a == nil {
		// Unreachable through HandleWebTransport; refuse rather than run open.
		closeRefused(sess, moqt.UnauthorizedSessionErrorCode, "not admitted")
		return
	}
	if a.refusal != "" {
		// A WebSocket session refused at connect: see handleWebSocket.
		closeRefused(sess, moqt.UnauthorizedSessionErrorCode, a.refusal)
		return
	}
	s.serveSession(sess)
}

// relayPeer handles inbound native QUIC sessions. What the handshake made
// the session decides (peer_trust.go): a relay peer is served without
// asking; any other native-QUIC session is admitted exactly like a
// WebTransport client, since speaking the native protocol is not itself
// proof of being a peer.
func (s *Server) relayPeer(sess *moqt.Session) {
	a := admissionFrom(sess.Context())
	if a == nil {
		// Unreachable through ConnContext; refuse rather than run open.
		closeRefused(sess, moqt.UnauthorizedSessionErrorCode, "not admitted")
		return
	}
	state := sess.ConnectionState().TLS
	if isSelf(state, s.ownCertificate()) {
		// This relay dialed itself through a name among its peers; the
		// dialing side drops the session too. Anything else that presents
		// this relay's own peer certificate is dropped the same way.
		slog.Info("relay: session dropped: it presented this relay's own peer certificate (a relay that reached itself; anything else needs a certificate of its own)",
			"remote", sess.RemoteAddr())
		a.decide(refusedGrant, auth.Request{})
		closeRefused(sess, moqt.NoError, "self")
		return
	}
	if class, identity := classify(state); class == classPeer {
		slog.Info("relay: peer session", "remote", sess.RemoteAddr(), "identity", identity)
		a.decide(nil, auth.Request{})
		s.serveSession(sess)
		return
	}
	req := s.nativeRequest(sess)
	g, release, err := s.admitClient(sess.Context(), req)
	if err != nil {
		// Closed before the decision: a subscribe the client already sent
		// then fails with the session's error (unauthorized), not with the
		// refused grant's "track does not exist", so the client learns why:
		// refused, unavailable, or full, as a WebSocket session is told.
		closeRefused(sess, moqt.UnauthorizedSessionErrorCode, refusalReason(err))
		a.decide(refusedGrant, req)
		return
	}
	defer release()
	if g != nil && g.Anonymous() {
		a.countPending(&s.pendingAnonymous)
		defer a.unwatch()
	}
	a.decide(g, req)
	s.serveSession(sess)
}

// closeRefused closes a session the relay does not serve, with code and
// reason. The session is ending either way; a close that fails is logged.
func closeRefused(sess *moqt.Session, code moqt.SessionErrorCode, reason string) {
	if err := sess.CloseWithError(code, reason); err != nil {
		slog.Debug("relay: closing a session it does not serve failed", "remote", sess.RemoteAddr(), "reason", reason, "error", err)
	}
}

// serveSession is the shared core for Relay, relayPeer and maintainPeer.
// gomoqt holds the session to what its credentials grant (ServeAuth): the
// announcements it reads from the session are the ones it may publish.
func (s *Server) serveSession(sess *moqt.Session) {
	s.init()
	if _, err := sessionGrant(sess.Context()); err != nil {
		return
	}
	a := admissionFrom(sess.Context())
	checked := a != nil && a.grant != nil
	var l *lease
	if checked {
		a.served.Store(true)
		// Registered first so that it runs last: after the close below,
		// with the session's final byte totals and close cause. Counted in
		// sessionEnds, since it can run after Shutdown has returned.
		s.sessionEnds.add()
		defer func() {
			defer s.sessionEnds.done()
			s.reportEnd(sess.Context(), a.req, sess.Stats(), sessionEndReason(a, l, context.Cause(sess.Context())))
		}()
	}
	// Registered before the close below, so that it runs after it, with the
	// session's final byte totals and close cause.
	transport, class := sessionTransport(a), admittedClass(a).String()
	addr := sess.RemoteAddr().String()
	started := time.Now()
	metricSessionsTotal.WithLabelValues(transport, class).Inc()
	defer func() {
		stats := sess.Stats()
		reason := sessionEndReason(a, l, context.Cause(sess.Context()))
		metricSessionBytes.WithLabelValues(transport, class, "sent").Add(float64(stats.BytesSent))
		metricSessionBytes.WithLabelValues(transport, class, "received").Add(float64(stats.BytesReceived))
		metricSessionsClosed.WithLabelValues(transport, class, reason).Inc()
		slog.Info("relay: session ended", sessionEndAttrs(a, addr, reason, time.Since(started), stats)...)
	}()
	defer sess.CloseWithError(moqt.NoError, moqt.NoError.String())
	if checked {
		if l = startLease(sess.Context(), sess, s.Authorize, a.req, a.grant.Revalidate(), s.usage); l != nil {
			defer l.stop()
		}
		if a.grant.Anonymous() {
			a.watch(s.authDeadline(), func() {
				metricSessionsEnded.WithLabelValues(endUnbound).Inc()
				slog.Info("relay: session closed: it held no credential in time", "id", a.req.ID, "remote", a.req.Remote)
				_ = sess.CloseWithError(moqt.UnauthorizedSessionErrorCode, endUnboundMessage) // not actionable: the session is ending either way
			})
			defer a.unwatch()
		}
	}

	metricSessionsActive.Inc()
	defer metricSessionsActive.Dec()

	s.sampler.addSession(addr, sess)
	sampleSessionStats(sess, addr) // immediate first sample
	defer s.sampler.removeSession(addr)

	slog.Info("relay: new session", sessionStartAttrs(a, sess.ConnectionState(), addr, checked)...)

	announced, err := sess.AcceptAnnounce("/")
	if err != nil {
		slog.Warn("failed to accept announcement", "error", err)
		return
	}
	for {
		ann, err := announced.ReceiveAnnouncement(sess.Context())
		if err != nil {
			slog.Warn("relay: announcements loop ended",
				"remote", sess.RemoteAddr(),
				"error", err,
				"reader_ctx_err", announced.Context().Err(),
				"sess_ctx_err", sess.Context().Err())
			return
		}

		slog.Debug("relay: received announcement",
			"node", s.Config.NodeID,
			"broadcast_path", ann.BroadcastPath(),
			"hops", len(ann.HopIDs()),
			"remote", sess.RemoteAddr(),
		)

		handler := newRelayHandler(ann, sess, s.Config.NodeID,
			s.Config.GroupCacheSize, s.framePool, s.sampler)
		handler.tracks.maxGroupBytes = int64(s.Config.MaxGroupBytes)

		slog.Debug("relay: created relayHandler",
			"node", s.Config.NodeID,
			"broadcast_path", ann.BroadcastPath(),
			"active", ann.IsActive(),
		)

		// Route selection: only replace an existing active handler if the new
		// route is strictly better. The decision and the TrackMux install are
		// performed under routeMu so they are atomic w.r.t. promoteAlternate
		// (and w.r.t. a concurrent election on another session): a promotion can
		// never clobber a freshly-elected route, nor vice versa.
		s.routeMu.Lock()
		rejected := false
		candidateStats := handler.RouteStats()
		if _, existing := s.TrackMux.TrackHandler(ann.BroadcastPath()); existing != nil {
			if rr, ok := existing.(RouteReporter); ok {
				currentStats := rr.RouteStats()
				decision := compareRoutes(candidateStats, currentStats)
				if !decision.accepted() {
					metricRouteRejections.WithLabelValues(decision.String()).Inc()
					slog.Debug("relay: route rejected",
						"node", s.Config.NodeID,
						"broadcast_path", ann.BroadcastPath(),
						"reason", decision.String(),
						"current_hops", currentStats.Hops,
						"current_rtt_ms", currentStats.RTT.Milliseconds(),
						"current_bitrate_bps", currentStats.EstimatedBitrate,
						"candidate_hops", candidateStats.Hops,
						"candidate_rtt_ms", candidateStats.RTT.Milliseconds(),
						"candidate_bitrate_bps", candidateStats.EstimatedBitrate,
					)
					// Retain as an alternate instead of discarding: if the active
					// route's announcement later ends (e.g. the publisher moved and
					// the incumbent publication is retracted shortly after this one
					// was rejected), it is promoted so subscribers are not left
					// stranded. See retainRoute / promoteAlternate.
					s.retainRouteLocked(handler)
					rejected = true
				} else {
					metricRouteReplacements.WithLabelValues(decision.String()).Inc()
					slog.Info("relay: route replaced",
						"node", s.Config.NodeID,
						"broadcast_path", ann.BroadcastPath(),
						"reason", decision.String(),
						"displaced_hops", currentStats.Hops,
						"displaced_rtt_ms", currentStats.RTT.Milliseconds(),
						"displaced_bitrate_bps", currentStats.EstimatedBitrate,
						"candidate_hops", candidateStats.Hops,
						"candidate_rtt_ms", candidateStats.RTT.Milliseconds(),
						"candidate_bitrate_bps", candidateStats.EstimatedBitrate,
					)
					// Gracefully drain the displaced handler.
					if dr, ok := existing.(Drainable); ok {
						dr.Drain(DrainTimeout)
					}
				}
			}
		}
		if !rejected {
			slog.Info("relay: route accepted (new broadcast)",
				"node", s.Config.NodeID,
				"broadcast_path", ann.BroadcastPath(),
				"hops", candidateStats.Hops,
				"rtt_ms", candidateStats.RTT.Milliseconds(),
				"bitrate_bps", candidateStats.EstimatedBitrate,
			)
			s.installRoute(handler)
		}
		s.routeMu.Unlock()
		if rejected {
			continue
		}
	}
}

// installRoute wires a winning relayHandler as the active route for its
// broadcast path: metric accounting, session-end cancellation, and
// registration in the TrackMux. It also schedules recovery —
// when this route's announcement ends, any retained alternate is promoted.
func (s *Server) installRoute(h *relayHandler) {
	slog.Debug("relay: installing route",
		"node", s.Config.NodeID,
		"broadcast_path", h.announcement.BroadcastPath(),
	)

	// Track the broadcast route and release it when the handler's context is
	// cancelled (covers both normal session end and drain expiry).
	metricBroadcastsActive.Inc()
	context.AfterFunc(h.ctx, func() { metricBroadcastsActive.Dec() })

	// Session-end cleanup of the handler's child context is registered in
	// newRelayHandler (where the session is guaranteed non-nil), not here.

	source := ""
	if h.session != nil && h.session.RemoteAddr() != nil {
		source = h.session.RemoteAddr().String()
	}
	s.setPathStatus(h.announcement.BroadcastPath(), h.RouteStats(), source, h)

	// Recovery on incumbent-end: promote a retained alternate for this path
	// when this route's announcement ends, so the path is not left stranded.
	// Run asynchronously because Announcement.end() invokes AfterFunc callbacks
	// inline; promotion re-enters the TrackMux and must run only after end()
	// (and TrackMux's own removal handler) has fully completed.
	h.announcement.AfterFunc(func() {
		s.clearPathStatus(h.announcement.BroadcastPath(), h)
		go s.promoteAlternate(h.announcement.BroadcastPath())
	})

	s.TrackMux.Announce(h.announcement, h)
}

// alternate is a retained fallback route: a route-election loser kept alive so
// it can be promoted if the active route's announcement ends. stop deregisters
// its discardAlternate callback, so promotion/replacement can remove the
// callback instead of leaving it to fire as a no-op later.
type alternate struct {
	handler *relayHandler
	stop    func() bool
}

// retainRoute keeps a route-election loser alive as the alternate for its
// broadcast path instead of cancelling it. At most one alternate per path is
// retained, and it is the BEST seen (by compareRoutes), not merely the latest.
// Promotion only ever fires on a definitive announcement-end, so this
// introduces no route oscillation. Public wrapper; callers already holding
// routeMu (serveSession's election) use retainRouteLocked.
func (s *Server) retainRoute(h *relayHandler) {
	s.routeMu.Lock()
	defer s.routeMu.Unlock()
	s.retainRouteLocked(h)
}

// retainRouteLocked is retainRoute assuming routeMu is held. Because the whole
// body runs under routeMu, discardAlternate (which needs routeMu) cannot fire
// mid-body — so the alternate can be stored before its cleanup AfterFunc is
// registered without risk of stranding, and alt.stop can be assigned without
// a second critical section.
func (s *Server) retainRouteLocked(h *relayHandler) {
	// Never retain an already-dead handler.
	if !h.announcement.IsActive() || h.ctx.Err() != nil {
		h.cancel()
		return
	}
	path := h.announcement.BroadcastPath()

	// Keep the best alternate per path: if the existing alternate is at least
	// as good as the new one, keep it and drop the new one. Otherwise the new
	// one replaces the old — so promotion can never install a strictly worse
	// route than one the relay had already accepted and discarded.
	if prev := s.alternates[path]; prev != nil {
		if !compareRoutes(h.RouteStats(), prev.handler.RouteStats()).accepted() {
			h.cancel()
			return
		}
		if prev.stop != nil {
			prev.stop()
		}
		prev.handler.cancel()
		metricRelayRoutesRetained.Dec()
	}

	// Store first, then register the cleanup AfterFunc. If the announcement
	// ended between the liveness check above and here, AfterFunc fires
	// discardAlternate asynchronously; that goroutine blocks on routeMu (held
	// here) and, once released, finds h in the map and removes it. No IsActive
	// re-check is needed.
	alt := &alternate{handler: h}
	s.alternates[path] = alt
	metricRelayRoutesRetained.Inc()
	alt.stop = h.announcement.AfterFunc(func() {
		s.discardAlternate(path, h)
	})
}

// discardAlternate removes h from the retained alternates for path if it is
// still the retained alternate, then cancels it. Idempotent; a no-op if h has
// already been replaced or promoted.
func (s *Server) discardAlternate(path moqt.BroadcastPath, h *relayHandler) {
	s.routeMu.Lock()
	alt := s.alternates[path]
	if alt != nil && alt.handler == h {
		delete(s.alternates, path)
	} else {
		alt = nil
	}
	s.routeMu.Unlock()
	if alt != nil {
		metricRelayRoutesRetained.Dec()
		h.cancel()
	}
}

// promoteAlternate is invoked when the active route for a path ends. If a
// retained alternate is still live, it is installed as the new active route;
// otherwise the path is left unoccupied until a new announcement arrives.
//
// The whole pop + clobber-guard + install runs under routeMu, so it is atomic
// w.r.t. serveSession's election+install: the guard's read of TrackMux and the
// subsequent Announce cannot be interleaved by a concurrent election.
func (s *Server) promoteAlternate(path moqt.BroadcastPath) {
	s.routeMu.Lock()
	defer s.routeMu.Unlock()

	alt := s.alternates[path]
	if alt == nil {
		return
	}
	delete(s.alternates, path)
	metricRelayRoutesRetained.Dec()
	h := alt.handler

	// Deregister the discardAlternate callback (no-op if the announcement
	// already ended and it has fired).
	if alt.stop != nil {
		alt.stop()
	}

	if !h.announcement.IsActive() || h.ctx.Err() != nil {
		// The alternate died while retained; just release it.
		h.cancel()
		return
	}

	// Clobber guard: only promote into an empty or dead slot. Displacing the
	// incumbent ends its Announcement, which is what fires this promotion — so
	// the slot now holds the displacer (the route that just won election).
	// Promoting the alternate over it would subvert route selection. This check
	// is atomic with the install below because routeMu is held throughout.
	if ann, existing := s.TrackMux.TrackHandler(path); ann != nil {
		if rr, ok := existing.(RouteReporter); ok {
			if st := rr.RouteStats(); st.Alive {
				// Slot holds a live route; discard the alternate.
				h.cancel()
				return
			}
		} else {
			// Unknown handler type; don't clobber it.
			h.cancel()
			return
		}
	}

	metricRelayRoutePromotions.Inc()
	slog.Info("relay: promoting retained route after incumbent ended",
		"broadcast_path", path)
	s.installRoute(h)
}

// handlePeerGoaway is the Dialer.OnGoaway callback: an upstream peer relay sent
// GOAWAY (a migration/drain hint). Route/subscription migration is the primary
// mobility mechanism; GOAWAY is observed and surfaced via metrics.
// Automatic re-dial to the new URI is future work (gomoqt delivers OnGoaway
// without identifying which peer session originated it).
func handlePeerGoaway(newSessionURI string) {
	redirect := "absent"
	if newSessionURI != "" {
		redirect = "present"
	}
	metricPeerGoawayReceived.WithLabelValues(redirect).Inc()
	slog.Info("relay: upstream peer sent GOAWAY", "new_session_uri", newSessionURI)
}

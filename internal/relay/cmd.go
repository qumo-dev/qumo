package relay

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/http/pprof"
	"os"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/qumo-dev/gomoqt/moqt"
	"github.com/qumo-dev/qumo/internal/auth"
	"github.com/qumo-dev/qumo/internal/certreload"
	"github.com/qumo-dev/qumo/internal/cors"
	"github.com/qumo-dev/qumo/internal/envconfig"
	"github.com/qumo-dev/qumo/internal/gctune"
	"github.com/qumo-dev/qumo/internal/hostcpu"
	"github.com/qumo-dev/qumo/internal/hostmem"
	"github.com/qumo-dev/qumo/internal/hostnet"
	"github.com/qumo-dev/qumo/internal/meter"
	"github.com/qumo-dev/qumo/internal/placement"
	"github.com/qumo-dev/qumo/internal/quicconfig"
	"github.com/qumo-dev/qumo/internal/watermark"
)

// sanitizeLog strips CR and LF from s to prevent log injection.
func sanitizeLog(s string) string {
	return strings.NewReplacer("\r", "", "\n", "").Replace(s)
}

// Run starts the MoQ relay server.
//
// Configuration is read from environment variables:
//
//	RELAY_ADDR                   - listen address (default: ":4433", dual-stack:
//	                               binds both IPv4 and IPv6 so `localhost` works
//	                               on hosts where it resolves to ::1)
//	CERT_FILE                    - TLS certificate file (default: "certs/server.crt")
//	KEY_FILE                     - TLS key file (default: "certs/server.key")
//	CA_FILE                      - PEM CA certificate (optional): the relay CA.
//	                               A session whose client certificate it
//	                               verifies is a relay peer when the
//	                               certificate carries the peering name
//	                               (peer_trust.go). Unset: no session is one.
//	PEER_CERT_FILE, PEER_KEY_FILE - this relay's peer identity (optional), a
//	                               certificate CA_FILE issued for the peering
//	                               name; set together, and only with CA_FILE.
//	                               Needed to dial PEERS and to be dialed.
//	                               Also signs the key-set and usage
//	                               requests and the placement heartbeat
//	                               (internal/reqsign).
//	RELAY_NAME                   - node ID (default: "relay-" + hostname)
//	GROUP_CACHE_SIZE             - completed groups retained per track (default: 8)
//	MAX_GROUP_BYTES              - memory one group may take in the cache
//	                               (default: 67108864, 64 MiB)
//	FRAME_CAPACITY               - frame buffer size in bytes (default: 1500)
//	QUIC_*                 - QUIC transport settings: initial packet
//	                               size, path MTU discovery, keep-alive, idle
//	                               timeouts and receive windows
//	                               (quicConfigFromEnv lists them)
//	PEERS                        - comma-separated relays to dial: ip:port,
//	                               host:port (each of the host's addresses),
//	                               or an SRV name without a port (each
//	                               target at its port). Names are resolved
//	                               again every 30 s; peers that join are
//	                               dialed, peers that leave dropped
//	                               (peer_resolve.go).
//	                               Needs CA_FILE and the peer identity.
//	CORS_ALLOWED_ORIGINS     - comma-separated WebTransport origins allowed to
//	                           connect (default: same-origin only; "*" allows any;
//	                           "same-host" allows any port on the request's host).
//	                           Set this when serving the UI from a different
//	                           origin than the relay (e.g. a Vite dev server).
//	                           It applies to WebSocket upgrades too, where it is
//	                           the only check: browsers do not apply CORS to
//	                           WebSocket.
//	WS_PORT                  - TCP port to take WebSocket upgrades on, with
//	                           TLS (default: RELAY_ADDR's own), on
//	                           RELAY_ADDR's host and with CERT_FILE and
//	                           KEY_FILE. They are served as MoQ sessions over
//	                           QMux, for clients whose WebTransport does not
//	                           work (every browser on WebKit). On RELAY_ADDR's
//	                           port, TLS shares it with the plain HTTP served
//	                           there, so that a client reaches the relay at
//	                           one address over either transport. "0" serves
//	                           no TLS: WebSocket upgrades then arrive in plain
//	                           HTTP only, for a proxy that terminates TLS.
//	WS_ENABLE                - "0" to take no WebSocket upgrades at all
//	                           (default: on).
//	QUMO_HEARTBEAT_URL       - the relay's own URL in a control plane's
//	                           relay registry (PUT /v1/relays/<relay id>);
//	                           unset: no heartbeat (internal/placement). Needs
//	                           --role hub or edge.
//	QUMO_HEARTBEAT_HOST      - the relay's public name, reported with it
//	QUMO_HEARTBEAT_REGION    - the zone it runs in, reported with it
func Run(args []string) error {
	// Execution modes are flags (discoverable, self-documenting); secrets and
	// deployment configuration stay env vars (see relay-config.example.env).
	flags, err := parseRelayArgs(args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			relayUsage(os.Stdout)
			return nil
		}
		return err
	}

	// A relay still configured to ask an auth server must not start with
	// auth off instead.
	if os.Getenv("QUMO_AUTH_URL") != "" {
		return errors.New("QUMO_AUTH_URL is no longer supported: the relay verifies credentials itself; " +
			"unset it, and set QUMO_AUTH_KEYS to the key set")
	}
	if os.Getenv("MAX_CLIENT_SESSIONS") != "" {
		return errors.New("MAX_CLIENT_SESSIONS is no longer supported: the relay is full on what it measures; " +
			"unset it, and set MAX_MEMORY_PERCENT, MAX_CPU_PERCENT or MAX_EGRESS_KBPS")
	}

	gctune.Apply()

	addr := envconfig.String("RELAY_ADDR", ":4433")
	certFile := envconfig.String("CERT_FILE", "certs/server.crt")
	keyFile := envconfig.String("KEY_FILE", "certs/server.key")

	hostname, _ := os.Hostname()
	nodeID := envconfig.String("RELAY_NAME", "relay-"+hostname)

	groupCacheSize, err := envInt("GROUP_CACHE_SIZE", DefaultGroupCacheSize)
	if err != nil {
		return fmt.Errorf("invalid GROUP_CACHE_SIZE: %w", err)
	}
	maxGroupBytes, err := envInt("MAX_GROUP_BYTES", DefaultMaxGroupBytes)
	if err != nil {
		return fmt.Errorf("invalid MAX_GROUP_BYTES: %w", err)
	}
	frameCapacity, err := envInt("FRAME_CAPACITY", 1500)
	if err != nil {
		return fmt.Errorf("invalid FRAME_CAPACITY: %w", err)
	}
	// The watermarks the relay is full at (load.go).
	maxEgressKbps, err := watermark.FromEnv(watermark.EnvMaxEgressKbps)
	if err != nil {
		return err
	}
	maxCPUPercent, err := watermark.FromEnv(watermark.EnvMaxCPUPercent)
	if err != nil {
		return err
	}
	maxMemoryPercent, err := watermark.FromEnv(watermark.EnvMaxMemoryPercent)
	if err != nil {
		return err
	}
	// A watermark the relay can't keep stops it, as one it can't read does.
	if maxEgressKbps > 0 {
		if _, err := hostnet.Read(); err != nil {
			return fmt.Errorf("%s needs the host's line counters: %w", watermark.EnvMaxEgressKbps, err)
		}
	}
	if maxCPUPercent > 0 {
		if _, err := hostcpu.Read(); err != nil {
			return fmt.Errorf("%s needs the host's CPU times: %w", watermark.EnvMaxCPUPercent, err)
		}
	}
	if maxMemoryPercent > 0 {
		if _, err := hostmem.Read(); err != nil {
			return fmt.Errorf("%s needs the relay's memory limit: %w", watermark.EnvMaxMemoryPercent, err)
		}
	}
	quicConfig, err := quicConfigFromEnv()
	if err != nil {
		return err
	}
	quicconfig.LogEnvSet("relay")

	var peers []Peer
	for _, p := range splitAddrList(os.Getenv("PEERS")) {
		peers = append(peers, Peer{Address: p})
	}
	peerEntries, err := parsePeerEntries(peers)
	if err != nil {
		return fmt.Errorf("invalid PEERS: %w", err)
	}

	// Peer trust (peer_trust.go): a CA and this relay's own peer identity,
	// checked before anything is loaded so a settings mistake is what fails.
	trust, err := loadPeerTrust(os.Getenv("CA_FILE"), os.Getenv("PEER_CERT_FILE"), os.Getenv("PEER_KEY_FILE"), len(peers) > 0)
	if err != nil {
		return err
	}

	publicCert, err := loadPublicCertificate(certFile, keyFile)
	if err != nil {
		return fmt.Errorf("failed to setup TLS: %w", err)
	}

	ws, err := loadWebSocketSettings(addr)
	if err != nil {
		return err
	}

	switch {
	case trust.Identity() != "":
		slog.Info("relay: peering on: sessions with a certificate from CA_FILE that carries the peering name are peers",
			"ca_file", os.Getenv("CA_FILE"), "identity", trust.Identity())
	case trust.HasCA():
		slog.Info("relay: peers accepted: sessions with a certificate from CA_FILE that carries the peering name are peers; this relay has no peer certificate of its own (no PEER_CERT_FILE), so it dials none and no relay can dial it",
			"ca_file", os.Getenv("CA_FILE"))
	default:
		slog.Info("relay: peering off (no CA_FILE): every inbound session is admitted like a client")
	}

	// Session admission (admit.go): the relay verifies credentials itself
	// against a key set (QUMO_AUTH_KEYS: a URL or a file), or, without one,
	// runs with auth off.
	verifierCfg := auth.VerifierConfig{
		Keys:      os.Getenv("QUMO_AUTH_KEYS"),
		KeysCache: os.Getenv("QUMO_AUTH_KEYS_CACHE"),
		Token:     os.Getenv("QUMO_RELAY_TOKEN"),
	}
	usageURL := os.Getenv("QUMO_USAGE_URL")
	// With a peer identity, the key-set and usage requests are signed with
	// it (qumo-dev/qumo#601), beside the token: the control plane then knows
	// which relay calls from a key only that relay holds.
	signer, err := requestSigner(trust, usageURL != "" || auth.KeysDownloaded(verifierCfg.Keys) || os.Getenv(envHeartbeatURL) != "")
	if err != nil {
		return err
	}
	verifierCfg.Signer = signer
	// The placement heartbeat (internal/placement): the relay reports itself
	// to a control plane, signed with its peer identity.
	var heartbeat *placement.Reporter
	heartbeatCfg, reports, err := heartbeatConfigFromEnv(flags.Role, addr)
	if err != nil {
		return err
	}
	if reports {
		heartbeatCfg.Token, heartbeatCfg.Signer = verifierCfg.Token, signer
		heartbeat, err = placement.New(heartbeatCfg)
		if err != nil {
			return fmt.Errorf("%s: %w", envHeartbeatURL, err)
		}
		if signer == nil {
			slog.Warn("relay: the placement heartbeat is not signed (no PEER_CERT_FILE): a control plane that checks relay certificates refuses it")
		}
	}

	// The certificates are re-read while the relay runs (cert_reload.go):
	// every TLS configuration asks the reloader at each handshake. The
	// public certificate serves the WebSocket listener too; the QUIC
	// listener's configuration also carries the peer trust.
	certs := newCertReloader(certFiles{
		cert: certFile, key: keyFile,
		ca:       os.Getenv("CA_FILE"),
		peerCert: os.Getenv("PEER_CERT_FILE"), peerKey: os.Getenv("PEER_KEY_FILE"),
	}, publicCert, trust, signer)
	tlsConfig := serverTLS(certs.publicTLS(), certs.currentTrust)
	authorize := admitUnchecked
	var tickets TicketVerifier // nil: auth off verifies no tickets
	var verifier *auth.Verifier
	if verifierCfg.Keys != "" {
		v, err := auth.NewVerifier(verifierCfg)
		if err != nil {
			return err
		}
		verifier = v
		authorize = v.Authorize
		tickets = v
	} else {
		slog.Warn("relay: auth is off: no key set (QUMO_AUTH_KEYS), so every session is admitted unchecked")
	}
	var usageMeter *meter.Reporter
	if usageURL != "" {
		if verifier == nil {
			return errors.New("QUMO_USAGE_URL needs QUMO_AUTH_KEYS: usage is reported for the sessions the relay verifies")
		}
		usageMeter, err = meter.New(meter.Config{
			Name: "relay", URL: usageURL, Token: verifierCfg.Token, Signer: signer,
		})
		if err != nil {
			return fmt.Errorf("QUMO_USAGE_URL: %w", err)
		}
	}

	relayCfg := Config{
		WebSocket:      ws.enabled,
		NodeID:         nodeID,
		Role:           flags.Role,
		GroupCacheSize: groupCacheSize,
		MaxGroupBytes:  maxGroupBytes,
		FrameCapacity:  frameCapacity,
		Peers:          peers,
		NextSessionURI: os.Getenv("GOAWAY_REDIRECT_URI"),

		MaxEgressKbps:    maxEgressKbps,
		MaxCPUPercent:    maxCPUPercent,
		MaxMemoryPercent: maxMemoryPercent,
	}

	// Setup signal handling for graceful shutdown
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	// Create relay server
	httpMux := http.NewServeMux()

	// Dialing peers: the peer identity as the client certificate, the peering
	// name as the server name, the CA as the only root (peer_trust.go). The
	// dialer advertises only the moqt ALPN: with "h3" too, ALPN would pick
	// h3 and QPACK decompression fail. Without a peer identity there are no
	// PEERS to dial (loadPeerTrust), so the dialer never runs.
	var peerDialTLS *tls.Config
	if trust.Identity() != "" {
		peerDialTLS = dialerTLS(certs.currentTrust)
	}

	// Override the QUIC listener's UDP receive buffer (SO_RCVBUF) to a
	// burst-safe size. RELAY_UDP_RCVBUF env var controls the value in bytes;
	// defaults to 256 KB (262144) which is well above the Windows default
	// (~8 KB) and matches Linux auto-tuning. Set to 0 to disable the override
	// and use the OS default.
	customLN := customQUICListener()
	moqtServer := &moqt.Server{
		Addr:               addr,
		TLSConfig:          tlsConfig,
		QUICConfig:         quicConfig,
		WebTransportServer: moqt.NewWebTransportServer(httpMux),
		NextSessionURI:     relayCfg.NextSessionURI,
	}
	if customLN != nil {
		moqtServer.ListenFunc = customLN
	}
	trackMux := moqt.NewTrackMux(moqt.NewHopID())
	relayServer := &Server{
		MOQServer: moqtServer,
		MOQDialer: &moqt.Dialer{
			TLSConfig:  peerDialTLS,
			QUICConfig: quicConfig,
			OnGoaway:   handlePeerGoaway,
		},
		Config:          &relayCfg,
		TrackMux:        trackMux,
		AllowedOrigins:  cors.LoadAllowed(),
		Authorize:       authorize,
		Tickets:         tickets,
		Meter:           usageMeter,
		PeerCertificate: certs.ownCertificate,
	}

	httpMux.HandleFunc("/", relayServer.HandleWebTransport)
	httpMux.HandleFunc("/health", relayServer.ServeHealth)
	httpMux.HandleFunc("/routes", relayServer.ServeStatus)
	httpMux.Handle("/metrics", promhttp.Handler())

	// /debug/stages exposes gomoqt's per-stage accept pipeline counters when the
	// instrumented gomoqt is linked (-tags instrument); the default build
	// registers a stub returning "{}". See debug_stages_{noop,instrument}.go.
	registerStagesDebug(httpMux, relayServer)

	// Optional net/http/pprof endpoints, off by default. pprof exposes runtime
	// internals (heap object graphs, goroutine stacks) so it is gated behind
	// RELAY_PPROF=1 and should only be enabled on a trusted/loopback interface.
	// Intended for capacity profiling under load (e.g. drive the relay to the
	// session ceiling via qumo loadgen and capture /debug/pprof/{heap,profile}).
	if os.Getenv("RELAY_PPROF") != "" {
		httpMux.HandleFunc("/debug/pprof/", pprof.Index)
		httpMux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
		httpMux.HandleFunc("/debug/pprof/profile", pprof.Profile)
		httpMux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
		httpMux.HandleFunc("/debug/pprof/trace", pprof.Trace)
		log.Printf("\t%-8s: pprof (RELAY_PPROF on)\n", "/debug/pprof/")
		enableContentionProfiles()
	}

	httpServer := &http.Server{
		Addr:              addr,
		Handler:           httpMux,
		ReadHeaderTimeout: 5 * time.Second,
	}

	// WebSocket with TLS takes WebSocket upgrades alone; the health, status
	// and metrics routes stay in plain HTTP. By default the two share
	// RELAY_ADDR's TCP port, told apart by how a connection starts.
	webSocketServer := func(ln net.Listener) server {
		return listenerServer{
			Server: &http.Server{
				Handler:           http.HandlerFunc(relayServer.HandleWebSocket),
				TLSConfig:         &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: certs.certificate},
				ReadHeaderTimeout: 5 * time.Second,
				// A WebSocket upgrade is HTTP/1.1.
				TLSNextProto: map[string]func(*http.Server, *tls.Conn, http.Handler){},
			},
			listener: ln,
			tls:      true,
		}
	}
	httpServers := servers{httpServer}
	switch {
	case ws.shared:
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			return fmt.Errorf("listen on RELAY_ADDR %s: %w", addr, err)
		}
		tlsListener, plainListener := splitTLS(ln)
		httpServers = servers{
			listenerServer{Server: httpServer, listener: plainListener},
			webSocketServer(tlsListener),
		}
	case ws.addr != "":
		ln, err := net.Listen("tcp", ws.addr)
		if err != nil {
			return fmt.Errorf("WS_PORT: listen on %s: %w", ws.addr, err)
		}
		httpServers = append(httpServers, webSocketServer(ln))
	}

	log.Printf("\t%-8s: %s\n", "Host", sanitizeLog(addr))
	log.Printf("\t%-8s: %s\n", "Node ID", sanitizeLog(relayCfg.NodeID))
	if relayCfg.Role != "" {
		log.Printf("\t%-8s: %s\n", "Role", sanitizeLog(relayCfg.Role))
	}
	log.Printf("\t%-8s: WebTransport endpoint\n", "/")
	switch {
	case ws.shared:
		log.Printf("\t%-8s: WebSocket (QMux) endpoint, with TLS on the same TCP port\n", "/")
	case ws.addr != "":
		log.Printf("\t%-8s: WebSocket (QMux) endpoint, with TLS on %s\n", "/", sanitizeLog(ws.addr))
	case ws.enabled:
		log.Printf("\t%-8s: WebSocket (QMux) endpoint, in plain HTTP only: needs TLS in front\n", "/")
	}
	log.Printf("\t%-8s: health probe\n", "/health")
	log.Printf("\t%-8s: Prometheus metrics\n", "/metrics")
	for _, p := range relayCfg.Peers {
		log.Printf("\t%-8s: %s\n", "Peer", sanitizeLog(p.Address))
	}
	switch {
	case trust.Identity() != "":
		log.Printf("\t%-8s: %s, trusting %s\n", "Peering", sanitizeLog(trust.Identity()), sanitizeLog(os.Getenv("CA_FILE")))
	case trust.HasCA():
		log.Printf("\t%-8s: inbound only, trusting %s (no PEER_CERT_FILE)\n", "Peering", sanitizeLog(os.Getenv("CA_FILE")))
	default:
		log.Printf("\t%-8s: off (no CA_FILE)\n", "Peering")
	}
	if verifier != nil {
		log.Printf("\t%-8s: key set %s\n", "Auth", sanitizeLog(verifier.Source()))
		if usageMeter != nil {
			log.Printf("\t%-8s: %s\n", "Usage", sanitizeLog(usageURL))
		}
	} else {
		log.Printf("\t%-8s: off (no QUMO_AUTH_KEYS): every session is admitted unchecked\n", "Auth")
	}
	if heartbeat != nil {
		log.Printf("\t%-8s: %s\n", "Placement", sanitizeLog(heartbeat.URL()))
	}

	// The verifier refreshes its key set until the relay stops; the usage
	// meter sends usage until sessions finish reporting their end and then
	// flushes once more.
	verifierDone := make(chan struct{})
	stopVerifier := func() {}
	if verifier != nil {
		vctx, vcancel := context.WithCancel(context.WithoutCancel(ctx))
		stopVerifier = func() { vcancel(); <-verifierDone }
		go func() {
			defer close(verifierDone)
			verifier.Run(vctx)
		}()
	}
	defer stopVerifier()
	meterDone := make(chan struct{})
	stopMeter := func() {}
	if usageMeter != nil {
		mctx, mcancel := context.WithCancel(context.WithoutCancel(ctx))
		stopMeter = func() { mcancel(); <-meterDone }
		go func() {
			defer close(meterDone)
			usageMeter.Run(mctx)
		}()
	}
	defer stopMeter()
	// Deferred after stopMeter, so it runs before it: sessions report
	// their end after their connection closes, which can be after the
	// servers have shut down, and the last usage send must include them.
	defer relayServer.waitSessionEnds(endReportGrace)

	// Start peer connections in background
	go relayServer.connectPeers(ctx, peerEntries)
	// Ends with ctx; it only swaps what new handshakes are given.
	go certreload.Run(ctx, certs.reload)

	// The heartbeat reports serving while the relay can admit (with auth on,
	// while its key set is fresh enough), draining otherwise, and draining
	// when it shuts down, before its sessions are sent GOAWAY.
	var relayComponent server = relayServer
	if heartbeat != nil {
		relayServer.init()    // the load monitor the heartbeat reads
		var keys keyFreshness // nil with auth off
		if verifier != nil {
			keys = verifier
		}
		stopHeartbeat := heartbeat.Start(heartbeatLoadFunc(relayServer, keys))
		defer stopHeartbeat()
		relayComponent = drainFirst{server: relayServer, drain: stopHeartbeat}
	}

	// Delegate to testable helper that runs servers until ctx is cancelled
	if err := serveComponents(ctx, relayComponent, httpServers, 10*time.Second); err != nil {
		slog.Error("serveComponents failed", "err", err)
		cancel()
		return err
	}

	return nil
}

// endReportGrace bounds how long shutdown waits for closed sessions to report
// their end before the verifier's last usage send.
const endReportGrace = 5 * time.Second

// server is a minimal interface implemented by both *Server and
// *http.Server so we can unit-test the run/shutdown flow with fakes.
type server interface {
	ListenAndServe() error
	Shutdown(ctx context.Context) error
}

// drainFirst is a server whose Shutdown first runs drain: the relay reports
// draining to its control plane before it sends its sessions GOAWAY.
type drainFirst struct {
	server
	drain func()
}

func (d drainFirst) Shutdown(ctx context.Context) error {
	d.drain()
	return d.server.Shutdown(ctx)
}

// webSocketSettings is how the relay takes WebSocket upgrades.
type webSocketSettings struct {
	// enabled is whether it takes any.
	enabled bool
	// shared is whether it takes them with TLS on RELAY_ADDR's TCP port,
	// next to the plain HTTP served there.
	shared bool
	// addr is the TCP address of a TLS listener of their own, or "".
	addr string
}

// loadWebSocketSettings reads WS_ENABLE and WS_PORT. With TLS, WebSocket
// upgrades are taken on relayAddr's host: on its port unless WS_PORT names
// another.
func loadWebSocketSettings(relayAddr string) (webSocketSettings, error) {
	if !envconfig.Bool("WS_ENABLE", true) {
		return webSocketSettings{}, nil
	}
	ws := webSocketSettings{enabled: true}
	port := strings.TrimSpace(os.Getenv("WS_PORT"))
	if port == "" {
		ws.shared = true
		return ws, nil
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 0 || n > 65535 {
		return webSocketSettings{}, fmt.Errorf("invalid WS_PORT %q: a port number, or 0 for no TLS", port)
	}
	if n == 0 {
		return ws, nil
	}
	// RELAY_ADDR's own check is its listener's: without a host to take
	// from it, the port is opened on every address.
	host, relayPort, _ := net.SplitHostPort(relayAddr) // not actionable: see above
	if port == relayPort {
		ws.shared = true
		return ws, nil
	}
	ws.addr = net.JoinHostPort(host, port)
	return ws, nil
}

// listenerServer is an HTTP server that serves a listener it was given, in
// plain HTTP or, with tls set, with the certificates of its TLSConfig.
type listenerServer struct {
	*http.Server
	listener net.Listener
	tls      bool
}

func (s listenerServer) ListenAndServe() error {
	var err error
	if s.tls {
		err = s.ServeTLS(s.listener, "", "")
	} else {
		err = s.Serve(s.listener)
	}
	// Two servers that share a port share its listener: shutting one down
	// closes it under the other, which is that other's shutdown too.
	if errors.Is(err, net.ErrClosed) {
		return http.ErrServerClosed
	}
	return err
}

// servers runs several servers as one: ListenAndServe returns when the
// first of them does, and Shutdown shuts them all down.
type servers []server

func (ss servers) ListenAndServe() error {
	errs := make(chan error, len(ss))
	for _, s := range ss {
		go func() {
			// A panic ends this server like an error, so that the caller
			// shuts the others down instead of the process dying.
			defer func() {
				if r := recover(); r != nil {
					errs <- fmt.Errorf("panic in ListenAndServe: %v", r)
				}
			}()
			errs <- s.ListenAndServe()
		}()
	}
	// The others end at Shutdown, which the caller runs once this returns.
	return <-errs
}

func (ss servers) Shutdown(ctx context.Context) error {
	var errs []error
	for _, s := range ss {
		errs = append(errs, s.Shutdown(ctx))
	}
	return errors.Join(errs...)
}

// serveComponents starts the provided servers and blocks until ctx is cancelled
// or either server stops (returns or panics), then shuts both down.
// It recovers panics from ListenAndServe goroutines, returns the first
// observed error, and performs a graceful shutdown of both servers.
//
// Design notes:
//   - serveComponents owns panic recovery and error reporting but does *not*
//     call the caller's cancel; the caller decides how to handle returned
//     errors (and may cancel the parent context).
//   - We use explicit Shutdown() calls because ListenAndServe blocks until the
//     server stops (it does not return on context cancellation by itself).
func serveComponents(ctx context.Context, relaySrv server, httpSrv server, shutdownTimeout time.Duration) error {
	// Create a derived cancellable context we can cancel when servers exit.
	derivedCtx, derivedCancel := context.WithCancel(ctx)
	defer derivedCancel()

	g, gctx := errgroup.WithContext(derivedCtx)

	g.Go(func() (retErr error) {
		defer func() {
			if r := recover(); r != nil {
				slog.Error("panic in relay ListenAndServe", "panic", r)
				derivedCancel()
				retErr = fmt.Errorf("panic in relay ListenAndServe: %v", r)
			}
		}()

		if err := relaySrv.ListenAndServe(); err != nil {
			derivedCancel()
			return fmt.Errorf("relay ListenAndServe: %w", err)
		}
		derivedCancel()
		return nil
	})

	g.Go(func() (retErr error) {
		defer func() {
			if r := recover(); r != nil {
				slog.Error("panic in HTTP ListenAndServe", "panic", r)
				derivedCancel()
				retErr = fmt.Errorf("panic in HTTP ListenAndServe: %v", r)
			}
		}()

		if err := httpSrv.ListenAndServe(); err != nil {
			if errors.Is(err, http.ErrServerClosed) {
				derivedCancel()
				return nil
			}
			derivedCancel()
			return fmt.Errorf("http ListenAndServe: %w", err)
		}
		derivedCancel()
		return nil
	})

	// Supervisor: when derived context is done, perform graceful shutdown.
	shutdownDone := make(chan struct{})
	go func() {
		<-gctx.Done()

		shutdownCtx, shutdownCancel := context.WithTimeout(context.WithoutCancel(gctx), shutdownTimeout)
		defer shutdownCancel()

		if err := relaySrv.Shutdown(shutdownCtx); err != nil {
			slog.Error("relay shutdown error", "err", err)
		}
		if err := httpSrv.Shutdown(shutdownCtx); err != nil {
			slog.Error("HTTP server shutdown error", "err", err)
		}

		close(shutdownDone)
	}()

	// Wait for goroutines to finish; err will be first non-nil error (if any).
	err := g.Wait()

	// Ensure shutdown completed before returning.
	<-shutdownDone

	return err
}

func envInt(key string, defaultVal int) (int, error) {
	v := os.Getenv(key)
	if v == "" {
		return defaultVal, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, err
	}
	return n, nil
}

// loadPublicCertificate reads the relay's public certificate (CERT_FILE,
// KEY_FILE), as it starts; the reloader reads it again while it runs.
func loadPublicCertificate(certFile, keyFile string) (tls.Certificate, error) {
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("failed to load TLS certificates: %w", err)
	}
	return cert, nil
}

// relayUsage writes the `qumo relay` flag summary to w. Flags cover execution
// modes only; everything else is configured via environment variables (see
// relay-config.example.env) to keep secrets out of argv and stay 12-factor
// friendly for container deployment.
func relayUsage(w io.Writer) {
	const help = `Usage: qumo relay [flags]

Start the MoQT relay server.

Flags:
  --role <hub|edge>  node topology role, logged for operator visibility only
                     (default: flat / single-node); connection topology is
                     controlled by PEERS, not this flag

All other configuration is via environment variables;
see relay-config.example.env for the full list.
`
	_, _ = io.WriteString(w, help)
}

// relayFlags holds parsed `qumo relay` execution-mode flags. Execution modes
// are flags; secrets and deployment configuration stay env (see
// relay-config.example.env). Add future runtime knobs (e.g. --log-level) here.
type relayFlags struct {
	// Role is an operator-facing label for this node's topology role: "hub"
	// (inter-region), "edge" (client-facing), or empty for a flat / single-node
	// relay. It is logged at startup for visibility only — it does not shape
	// connection behavior; that is controlled by PEERS.
	// Flag-only (no env equivalent) to avoid two sources of truth.
	Role string
}

// parseRelayArgs parses `qumo relay` flags into a relayFlags. flag.ErrHelp is
// returned as-is so Run can render usage and exit 0.
func parseRelayArgs(args []string) (relayFlags, error) {
	var f relayFlags
	fs := flag.NewFlagSet("qumo relay", flag.ContinueOnError)
	fs.SetOutput(io.Discard) // Run owns help/usage rendering
	fs.StringVar(&f.Role, "role", "",
		`operator-facing topology label: "hub" (inter-region) or "edge" `+
			`(client-facing); empty (default) is a flat / single-node relay. `+
			`Logged for visibility only — does not affect connection behavior `+
			`(see PEERS).`)
	if err := fs.Parse(args); err != nil {
		return relayFlags{}, err
	}
	if fs.NArg() > 0 {
		return relayFlags{}, fmt.Errorf("unexpected argument: %s", fs.Arg(0))
	}
	return f, nil
}

// Sampling rates for the block and mutex profiles under RELAY_PPROF.
const (
	// pprofBlockRateNs samples about one blocking event per 10 µs spent
	// blocked (runtime.SetBlockProfileRate).
	pprofBlockRateNs = 10_000
	// pprofMutexFraction samples 1 in 10 contended mutex events
	// (runtime.SetMutexProfileFraction).
	pprofMutexFraction = 10
)

// enableContentionProfiles makes /debug/pprof/block and /debug/pprof/mutex
// record something: the runtime leaves both empty until a rate is set. Both
// cost something on every contended lock and blocking wait, so only
// RELAY_PPROF, which is already a profiling run, turns them on.
func enableContentionProfiles() {
	runtime.SetBlockProfileRate(pprofBlockRateNs)
	runtime.SetMutexProfileFraction(pprofMutexFraction)
}

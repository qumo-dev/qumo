// Package placement reports a relay to a control plane's placement, the
// registry that sends clients to relays: its heartbeat, PUT to the relay's
// own URL there (qumo-deploy's PUT /v1/relays/<relay id>) and signed with
// the relay's peer identity (internal/reqsign).
//
// A heartbeat says that the relay can take clients (serving) or no longer
// can (draining), how clients reach it, whether it is full and what load it
// carries. The relay alone judges whether it is full, from its watermarks;
// the heartbeat says what it judged, and the control plane takes it as said.
//
// A Reporter reports every 15 s while nothing changes, and within one load
// tick (2 s) of a change of fullness. A report the control plane does not
// take is retried after 2 s, then 4, 8 and at most 15, each with jitter. When
// it is stopped, it lets a report in flight finish and then reports draining
// once, so that draining is the last word.
package placement

import (
	"bytes"
	"context"
	crand "crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/qumo-dev/qumo/internal/reqsign"
)

// The statuses a heartbeat reports.
const (
	statusServing  = "serving"
	statusDraining = "draining"
)

// The roles a control plane places relays by.
const (
	RoleHub  = "hub"
	RoleEdge = "edge"
)

const (
	// interval is how often a relay reports while nothing changes: the
	// control plane drops a relay it has not heard from for a few of them.
	interval = 15 * time.Second
	// check is how often the Reporter looks whether a report is due: every
	// load tick of the relay (internal/relay), so that a change of fullness
	// reaches the control plane within about one reading.
	check = 2 * time.Second
	// reportTimeout bounds one report while the relay serves.
	reportTimeout = 3 * time.Second
	// drainTimeout bounds the draining report, which is sent once: with a
	// report in flight let finish first, both stay inside the 10 s the relay
	// gives its shutdown.
	drainTimeout = 5 * time.Second
	// backoff and maxBackoff space the retries of a report the control plane
	// did not take, each with jitter between half the wait and all of it.
	backoff    = 2 * time.Second
	maxBackoff = 15 * time.Second
	// maxReply bounds how much of a refusal's body is read into its error.
	maxReply = 512
)

// Config is where and as what a Reporter reports a relay.
type Config struct {
	// URL is the relay's own URL in the control plane's relay registry:
	// https, or http to a loopback host.
	URL string
	// Token, when set, is sent as a bearer token, for a control plane that
	// takes heartbeats by token rather than by signature.
	Token string
	// Signer, when set, signs each heartbeat with the relay's peer identity.
	Signer *reqsign.Signer
	// Region is the zone the relay runs in, as the control plane names it.
	Region string
	// Host is the relay's public name, the host clients are sent to.
	Host string
	// Port is the port clients connect to.
	Port int
	// Role is RoleHub or RoleEdge.
	Role string
}

// Load is the relay's load as a heartbeat reports it, the control plane's
// contract (qumo-deploy's placement heartbeatRequest). A figure the relay
// does not know is left out (nil), never sent as 0.
type Load struct {
	// Unavailable is set while the relay can admit no one, such as with
	// auth on and no key set fresh enough: it is reported as draining (the
	// control plane's only other status), so that no client is sent to it,
	// and as serving again once it can admit.
	Unavailable bool `json:"-"`
	// Full is whether the relay is full, as it judges from its watermarks.
	Full bool `json:"full"`
	// Sessions is the client sessions it holds.
	Sessions *int64 `json:"sessions,omitempty"`
	// EgressKbps, CPUPercent and MemoryPercent are the readings the
	// watermarks are judged by; MaxEgressKbps, MaxCPUPercent and
	// MaxMemoryPercent the watermarks, each left out while unset.
	EgressKbps       *int64 `json:"egress_kbps,omitempty"`
	CPUPercent       *int64 `json:"cpu_percent,omitempty"`
	MemoryPercent    *int64 `json:"memory_percent,omitempty"`
	MaxEgressKbps    *int64 `json:"max_egress_kbps,omitempty"`
	MaxCPUPercent    *int64 `json:"max_cpu_percent,omitempty"`
	MaxMemoryPercent *int64 `json:"max_memory_percent,omitempty"`
	// EgressBytes is the bytes the host has sent on its line, the counter
	// the egress rate is measured on.
	EgressBytes *int64 `json:"egress_bytes,omitempty"`
	// SessionsRefused is the client sessions refused for being full since
	// the relay started.
	SessionsRefused *int64 `json:"sessions_refused,omitempty"`
	// The streaming QoS summary: counts now (Broadcasts, Subscribers,
	// Peers, SessionsWebsocket), counts since the relay started, and the
	// RTT and packet loss of its sessions, left out while unknown.
	Broadcasts        *int64 `json:"broadcasts,omitempty"`
	Subscribers       *int64 `json:"subscribers,omitempty"`
	Peers             *int64 `json:"peers,omitempty"`
	SessionsWebsocket *int64 `json:"sessions_websocket,omitempty"`
	SessionsDropped   *int64 `json:"sessions_dropped,omitempty"`
	SubscriberSkips   *int64 `json:"subscriber_skips,omitempty"`
	GroupsAborted     *int64 `json:"groups_aborted,omitempty"`
	SubscribeErrors   *int64 `json:"subscribe_errors,omitempty"`
	MediaIngressBytes *int64 `json:"media_ingress_bytes,omitempty"`
	MediaEgressBytes  *int64 `json:"media_egress_bytes,omitempty"`
	RTTP95Ms          *int64 `json:"rtt_p95_ms,omitempty"`
	PacketLossPPM     *int64 `json:"packet_loss_ppm,omitempty"`
}

// body is what a heartbeat sends.
type body struct {
	Region string `json:"region"`
	Host   string `json:"host"`
	Port   int    `json:"port"`
	Role   string `json:"role"`
	Status string `json:"status"`
	Load
}

// A Reporter sends a relay's heartbeats.
type Reporter struct {
	cfg    Config
	client *http.Client
	// refusals logs the control plane's 401s, the first of a run only.
	refusals reqsign.Refusals
	// jitter spreads the retries, so that relays a control plane outage
	// failed together do not retry together; only run uses it.
	jitter *rand.ChaCha8
}

// New returns a Reporter as cfg configures it, or an error naming what is
// wrong in it.
func New(cfg Config) (*Reporter, error) {
	if err := reqsign.CheckURL(cfg.URL); err != nil {
		return nil, err
	}
	if cfg.Role != RoleHub && cfg.Role != RoleEdge {
		return nil, fmt.Errorf("the control plane places relays as %s or %s, got role %q", RoleHub, RoleEdge, cfg.Role)
	}
	if cfg.Port < 1 || cfg.Port > 65535 {
		return nil, fmt.Errorf("no port clients can connect to: %d", cfg.Port)
	}
	cfg.Region, cfg.Host = strings.TrimSpace(cfg.Region), strings.TrimSpace(cfg.Host)
	var seed [32]byte
	if _, err := crand.Read(seed[:]); err != nil {
		return nil, fmt.Errorf("seed the retry jitter: %w", err)
	}
	return &Reporter{
		cfg:    cfg,
		client: reqsign.NoRedirectClient(0), // each report has its own timeout
		jitter: rand.NewChaCha8(seed),
	}, nil
}

// URL is where r reports.
func (r *Reporter) URL() string { return r.cfg.URL }

// Start reports the relay, its load read from load at each check, until the
// returned stop is called, which reports draining, after a report in
// flight, and returns once it has. Calling stop again does nothing.
func (r *Reporter) Start(load func() Load) (stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.run(ctx, load)
	}()
	var once sync.Once
	return func() {
		once.Do(func() {
			cancel()
			<-done
		})
	}
}

// said is what a report says that a change of is sent at once: the status
// and whether the relay is full.
type said struct {
	status string
	full   bool
}

// saying is what a report of load says while the relay runs.
func saying(load Load) said {
	if load.Unavailable {
		return said{status: statusDraining, full: load.Full}
	}
	return said{status: statusServing, full: load.Full}
}

// state is what the control plane has taken, and the retries of what it
// has not.
type state struct {
	reported bool      // a report has been taken
	last     said      // what the last report taken said
	at       time.Time // when it was taken
	failures int       // reports failed in a row
	// failed is what the last failed report said: a change not yet tried is
	// sent at once, one tried and failed waits out the backoff.
	failed  said
	retryAt time.Time
}

// run reports serving (draining while the relay can admit no one) until ctx
// ends, then draining. A report in flight
// when ctx ends is let finish first, so that draining is the last word: a
// serving report landing after it would undo it.
func (r *Reporter) run(ctx context.Context, load func() Load) {
	ticker := time.NewTicker(check)
	defer ticker.Stop()
	var st state
	for {
		select {
		case <-ctx.Done():
			r.drain(ctx, load())
			return
		case now := <-ticker.C:
			// A tick and the end can both be ready (the end came during
			// a report): the end goes first.
			if ctx.Err() != nil {
				r.drain(ctx, load())
				return
			}
			r.step(ctx, now, load(), &st)
		}
	}
}

// step sends a report at now if one is due: the first, a change of status
// or fullness, or the periodic one, a retry each waiting out the backoff.
func (r *Reporter) step(ctx context.Context, now time.Time, load Load, st *state) {
	w := saying(load)
	var due bool
	if !st.reported || w != st.last {
		due = st.failures == 0 || w != st.failed || !now.Before(st.retryAt)
	} else {
		due = now.Sub(st.at) >= interval && !now.Before(st.retryAt)
	}
	if !due {
		return
	}
	// Not cut short by ctx: a report the relay's shutdown interrupted
	// could still land after draining.
	putCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), reportTimeout)
	defer cancel()
	if err := r.put(putCtx, w.status, load); err != nil {
		if st.failures == 0 {
			slog.Warn("placement: heartbeat failed; retrying with backoff", "url", r.cfg.URL, "err", err)
		}
		st.failures++
		st.failed = w
		st.retryAt = now.Add(retry(st.failures, r.jitter))
		return
	}
	// Each status said once, when the control plane first takes it.
	switch {
	case (!st.reported || st.last.status != w.status) && w.status == statusServing:
		slog.Info("placement: serving", "url", r.cfg.URL, "host", r.cfg.Host, "port", r.cfg.Port, "role", r.cfg.Role)
	case !st.reported || st.last.status != w.status:
		slog.Warn("placement: reported draining: the relay can admit no new session (with auth on, no key set loaded in the last 6 h)", "url", r.cfg.URL)
	case st.failures > 0:
		slog.Info("placement: heartbeat taken again", "url", r.cfg.URL, "failed", st.failures)
	}
	*st = state{reported: true, last: w, at: now}
}

// drain reports draining once.
func (r *Reporter) drain(ctx context.Context, load Load) {
	drainCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), drainTimeout)
	defer cancel()
	if err := r.put(drainCtx, statusDraining, load); err != nil {
		slog.Warn("placement: draining could not be reported; the control plane drops the relay once its heartbeats stop", "url", r.cfg.URL, "err", err)
		return
	}
	slog.Info("placement: draining", "url", r.cfg.URL)
}

// retry is the wait before retrying a report that failed for the nth time
// in a row, jittered by rng.
func retry(n int, rng *rand.ChaCha8) time.Duration {
	d := maxBackoff
	if n < 4 { // 2 s << 3 is past the cap already
		d = min(backoff<<(n-1), maxBackoff)
	}
	return d/2 + time.Duration(rng.Uint64()%uint64(d/2+1)) // the bias of % is under 1e-9
}

// put sends one report and returns an error unless the control plane took
// it.
func (r *Reporter) put(ctx context.Context, status string, load Load) (err error) {
	data, err := json.Marshal(body{
		Region: r.cfg.Region, Host: r.cfg.Host, Port: r.cfg.Port, Role: r.cfg.Role, Status: status,
		Load: load,
	})
	if err != nil {
		return fmt.Errorf("encode the heartbeat: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, r.cfg.URL, bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("build the heartbeat: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if r.cfg.Token != "" {
		req.Header.Set("Authorization", "Bearer "+r.cfg.Token)
	}
	if err := r.cfg.Signer.SignHeartbeat(req, data); err != nil {
		return err
	}
	resp, err := r.client.Do(req)
	if err != nil {
		return fmt.Errorf("send the heartbeat: %w", err)
	}
	defer func() { err = errors.Join(err, resp.Body.Close()) }()
	r.refusals.Observe(r.cfg.URL, resp)
	reply, err := io.ReadAll(io.LimitReader(resp.Body, maxReply))
	if err != nil {
		return fmt.Errorf("read the control plane's answer: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("the control plane answered %d: %s", resp.StatusCode, oneLine(string(reply)))
	}
	return nil
}

// oneLine is s trimmed, with CR and LF taken out, for a log line.
func oneLine(s string) string {
	return strings.NewReplacer("\r", "", "\n", " ").Replace(strings.TrimSpace(s))
}

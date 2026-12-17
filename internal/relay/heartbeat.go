package relay

import (
	"errors"
	"fmt"
	"math"
	"net"
	"os"
	"strconv"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"github.com/qumo-dev/qumo/internal/auth"
	"github.com/qumo-dev/qumo/internal/placement"
)

// The environment variables of the placement heartbeat (internal/placement).
const (
	// envHeartbeatURL is where the relay reports itself: its own URL in a
	// control plane's relay registry, PUT /v1/relays/<relay id> (the id is
	// the common name of the relay's peer certificate, which signs it).
	// Unset: no heartbeat.
	envHeartbeatURL = "QUMO_HEARTBEAT_URL"
	// envHeartbeatHost is the relay's public name, the host clients are sent
	// to.
	envHeartbeatHost = "QUMO_HEARTBEAT_HOST"
	// envHeartbeatRegion is the zone the relay runs in, as the control plane
	// names it.
	envHeartbeatRegion = "QUMO_HEARTBEAT_REGION"
)

// heartbeatConfigFromEnv returns where and as what the relay reports itself
// (QUMO_HEARTBEAT_URL, QUMO_HEARTBEAT_HOST, QUMO_HEARTBEAT_REGION), and
// whether it does: not while QUMO_HEARTBEAT_URL is unset. The role is the
// --role flag; the port is relayAddr's (RELAY_ADDR), where clients connect.
// The token and the signer are set by the caller.
func heartbeatConfigFromEnv(role, relayAddr string) (placement.Config, bool, error) {
	url := os.Getenv(envHeartbeatURL)
	if url == "" {
		return placement.Config{}, false, nil
	}
	_, portText, err := net.SplitHostPort(relayAddr)
	if err != nil {
		return placement.Config{}, false, fmt.Errorf("%s: the port clients connect to is RELAY_ADDR's: %w", envHeartbeatURL, err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		return placement.Config{}, false, fmt.Errorf("%s: RELAY_ADDR %q names no port clients can connect to", envHeartbeatURL, relayAddr)
	}
	return placement.Config{
		URL:    url,
		Region: os.Getenv(envHeartbeatRegion),
		Host:   os.Getenv(envHeartbeatHost),
		Port:   port,
		Role:   role,
	}, true, nil
}

// heartbeatLoad is the relay's load for a heartbeat: what its load monitor
// last judged and measured, and the counters and gauges its metrics keep,
// read in the process rather than from its /metrics page. A figure that
// can't be read is left out.
func (s *Server) heartbeatLoad() placement.Load {
	s.init()
	r := s.load.reading()
	l := placement.Load{
		Full:             r.full,
		EgressKbps:       known(r.egressKbps, r.egressKnown),
		CPUPercent:       known(r.cpuPercent, r.cpuKnown),
		MemoryPercent:    known(r.memoryPercent, r.memoryKnown),
		MaxEgressKbps:    known(r.maxEgressKbps, r.maxEgressKbps > 0),
		MaxCPUPercent:    known(r.maxCPUPercent, r.maxCPUPercent > 0),
		MaxMemoryPercent: known(r.maxMemoryPercent, r.maxMemoryPercent > 0),
	}
	if r.lineSentKnown && r.lineSent <= math.MaxInt64 {
		l.EgressBytes = known(int64(r.lineSent), true)
	}

	client := []string{"class", classClient.String()}
	websocket := append([]string{"transport", auth.TransportWebSocket}, client...)
	l.Sessions = openSessions(client)
	l.SessionsWebsocket = openSessions(websocket)
	l.SessionsDropped = count(sumSamples(metricSessionsClosed, append([]string{"reason", endDropped}, client...)...))
	full, errFull := sumSamples(metricSessionsRefused, "reason", refusalFull)
	share, errShare := sumSamples(metricSessionsRefused, "reason", refusalShare)
	l.SessionsRefused = count(full+share, errors.Join(errFull, errShare))
	l.Broadcasts = count(sumSamples(metricBroadcastsActive))
	l.Subscribers = count(sumSamples(metricSubscribersActive))
	l.Peers = count(sumSamples(metricPeersConnected))
	l.SubscriberSkips = count(sumSamples(metricSubscriberSkipsTotal))
	l.GroupsAborted = count(sumSamples(metricGroupsAbortedTotal))
	l.SubscribeErrors = count(sumSamples(metricSubscribeErrorsTotal))
	l.MediaIngressBytes = count(sumSamples(metricRelayIngressBytesTotal))
	l.MediaEgressBytes = count(sumSamples(metricRelayEgressBytesTotal))
	l.RTTP95Ms = measured(metricSessionRTTP95Seconds, 1000)
	l.PacketLossPPM = measured(metricConnPacketLossRatio, 1_000_000)
	return l
}

// openSessions is the sessions with labels want served less those ended.
func openSessions(want []string) *int64 {
	served, errServed := sumSamples(metricSessionsTotal, want...)
	ended, errEnded := sumSamples(metricSessionsClosed, want...)
	return count(served-ended, errors.Join(errServed, errEnded))
}

// sumSamples sums the samples c collects whose labels hold each name and
// value pair of want (name, value, name, value, ...).
func sumSamples(c prometheus.Collector, want ...string) (float64, error) {
	ch := make(chan prometheus.Metric)
	go func() {
		defer close(ch)
		c.Collect(ch)
	}()
	var sum float64
	var errs []error
	for m := range ch {
		var pb dto.Metric
		if err := m.Write(&pb); err != nil {
			errs = append(errs, err)
			continue
		}
		if !hasLabels(pb.GetLabel(), want) {
			continue
		}
		switch {
		case pb.Counter != nil:
			sum += pb.GetCounter().GetValue()
		case pb.Gauge != nil:
			sum += pb.GetGauge().GetValue()
		}
	}
	return sum, errors.Join(errs...)
}

// hasLabels reports whether labels hold each pair of want.
func hasLabels(labels []*dto.LabelPair, want []string) bool {
	for i := 0; i+1 < len(want); i += 2 {
		found := false
		for _, l := range labels {
			if l.GetName() == want[i] && l.GetValue() == want[i+1] {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// known is v when ok, else nothing.
func known(v int64, ok bool) *int64 {
	if !ok {
		return nil
	}
	return &v
}

// count is a count or a level read from the metrics, rounded, and 0 below
// zero; nothing when it could not be read.
func count(v float64, err error) *int64 {
	if err != nil {
		return nil
	}
	return whole(max(v, 0))
}

// measured is gauge g, which may be unknown (NaN), scaled by scale and
// rounded; nothing when unknown, unreadable or negative.
func measured(g prometheus.Gauge, scale float64) *int64 {
	v, err := sumSamples(g)
	if err != nil || v < 0 {
		return nil
	}
	return whole(v * scale)
}

// whole is v rounded, or nothing when it is no number an int64 holds.
func whole(v float64) *int64 {
	v = math.Round(v)
	if math.IsNaN(v) || v < math.MinInt64 || v >= math.MaxInt64 {
		return nil
	}
	return known(int64(v), true)
}

// keyFreshness is whether the relay's key set lets it admit a new session:
// the auth.Verifier's.
type keyFreshness interface {
	AdmitsNewSessions() bool
}

// heartbeatLoadFunc is what the heartbeat reads: s's load, unavailable
// while keys can admit no new session. With auth off (keys nil) a running
// relay admits, so it is never unavailable for that.
func heartbeatLoadFunc(s *Server, keys keyFreshness) func() placement.Load {
	return func() placement.Load {
		l := s.heartbeatLoad()
		l.Unavailable = keys != nil && !keys.AdmitsNewSessions()
		return l
	}
}

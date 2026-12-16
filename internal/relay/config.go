package relay

import (
	"strings"
	"time"
)

// splitAddrList splits PEERS, a comma-separated list of host:port entries,
// trimming whitespace and dropping empty entries.
func splitAddrList(raw string) []string {
	var addrs []string
	for a := range strings.SplitSeq(raw, ",") {
		a = strings.TrimSpace(a)
		if a != "" {
			addrs = append(addrs, a)
		}
	}
	return addrs
}

// Config holds the relay server configuration.
type Config struct {
	// NodeID is a human-readable identifier for this relay node, used as a
	// prefix in routing/metric labels (e.g. "[node]/path/track"). It is the
	// ops-facing label, not the MoQT protocol hop identity (that is the
	// TrackMux's random HopID — see moqt.NewHopID).
	NodeID string

	// Role is this node's topology role: "hub" (inter-region), "edge"
	// (client-facing), or empty for a flat / single-node relay. Set via the
	// `qumo relay --role` flag (execution mode); there is no env equivalent.
	Role string

	// GroupCacheSize is the number of completed groups each track's ring
	// retains for late/backfill subscribers. ≤0 falls back to
	// DefaultGroupCacheSize.
	GroupCacheSize int

	// MaxGroupBytes bounds the memory one group takes in the cache. A group
	// that would go past it is aborted. ≤0 falls back to DefaultMaxGroupBytes.
	MaxGroupBytes int

	// FrameCapacity is the capacity (bytes) of recycled frame buffers. ≤0
	// falls back to DefaultFramePool (DefaultNewFrameCapacity).
	FrameCapacity int

	// Peers is the list of relays to dial (peer_resolve.go). An entry with a
	// host name is resolved to all its addresses, again every
	// PeerResolveInterval, and each address is dialed, so a DNS name with
	// several records (e.g. relay-hubs.example.com:4433) connects to every
	// relay behind it, and to the ones that join it later. An entry without
	// a port is an SRV name. The relay discovers their announcements via
	// ANNOUNCE_PLEASE and registers them on the local TrackMux.
	Peers []Peer

	// PeerResolveInterval is how often the names in Peers are resolved
	// again. Zero or less is defaultPeerResolveInterval.
	PeerResolveInterval time.Duration

	// WebSocket makes HandleWebTransport also take WebSocket upgrades and
	// serve them as MoQ sessions over QMux, for clients whose WebTransport
	// does not work (every browser on WebKit). Such a session is admitted
	// exactly as a WebTransport one. The relay command sets it unless WS_ENABLE
	// turns it off.
	WebSocket bool

	// NextSessionURI is the redirect URI sent to clients/peers in a GOAWAY
	// message during graceful shutdown (gomoqt Server.NextSessionURI). Empty
	// means no redirect is advertised. GOAWAY is an escape-hatch primitive;
	// route/subscription migration is the primary mobility mechanism (#280).
	NextSessionURI string

	// MaxEgressKbps is the rate, in kbit/s, the host sends at on its line
	// (its default route's interface, headers and peers included) at which
	// the relay is full (load.go): placement then offers it last, and from
	// 10% above it new client sessions are refused. A hub's is set below an
	// edge's, so that a hub feeding its edges sends new clients to them.
	// Zero or less is no limit. Linux only.
	MaxEgressKbps int64

	// MaxCPUPercent is the share of the host's CPU, in percent of all of it,
	// at which the relay is full, with the same ceiling 10% above it. It
	// bounds what the line does not: streams small enough to fill the CPU
	// before the line. Zero or less is no limit. Linux only.
	MaxCPUPercent int64

	// MaxMemoryPercent is the share of the relay's memory limit (the tightest
	// cgroup memory.max over it, else the host's memory) its working set,
	// less the heap Go holds free, may take before the relay is full, with the same ceiling 10% above it: past the
	// limit the kernel kills the relay and every session with it. Zero or
	// less is no limit. Linux only.
	MaxMemoryPercent int64
}

// Peer represents a remote relay to connect to for announce discovery.
type Peer struct {
	// Address is the remote relay's host:port, such as "relay-tokyo:4433",
	// dialed over native QUIC (moqt://), or an SRV name without a port, such
	// as "_moqt._udp.relays.example.com", whose records give the hosts and
	// ports.
	Address string
}

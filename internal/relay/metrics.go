package relay

import (
	"sync/atomic"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/qumo-dev/qumo/internal/certreload"
)

// lineSentBytes is the line's byte counter as the load monitor last read
// it, which metricLineSentBytes exports.
var lineSentBytes atomic.Uint64

var (
	// certMetrics are qumo_relay_cert_reloads_total{cert,result} and
	// qumo_relay_cert_not_after_seconds{cert}, by certificate: public
	// (CERT_FILE) or peer (PEER_CERT_FILE and CA_FILE) (cert_reload.go).
	certMetrics = certreload.NewMetrics(prometheus.DefaultRegisterer, "relay")

	// metricSessionsActive tracks the number of currently active MoQT sessions
	// being served by Relay(). Replaces the active_connections field that was
	// previously tracked inside statusHandler.
	metricSessionsActive = promauto.NewGauge(prometheus.GaugeOpts{
		Namespace: "qumo",
		Subsystem: "relay",
		Name:      "sessions_active",
		Help:      "Current number of active MoQT relay sessions.",
	})

	// metricLoadFull is 1 while the relay is full (load.go): its line, its
	// host's CPU or its memory at their watermark, until back down to 90% of
	// it. A control plane's heartbeat can report it (qumo-deploy's does), so
	// that placement offers a full relay last.
	metricLoadFull = promauto.NewGauge(prometheus.GaugeOpts{
		Namespace: "qumo",
		Subsystem: "relay",
		Name:      "full",
		Help:      "1 while the relay is full: its line, host CPU or memory at the watermark (MAX_EGRESS_KBPS, MAX_CPU_PERCENT, MAX_MEMORY_PERCENT), until back down to 90% of it.",
	})

	// metricLineSentBytes is the bytes the host has sent on its line (the
	// interface egress is judged on), as last read (load.go): what a
	// provider's monthly traffic allowance is measured on, which the media
	// counters miss (headers, resends, peers). It resets when the interface
	// does, as a counter may.
	metricLineSentBytes = promauto.NewCounterFunc(prometheus.CounterOpts{
		Namespace: "qumo",
		Subsystem: "relay",
		Name:      "line_sent_bytes_total",
		Help:      "Bytes the host has sent on its line (its IPv4 default route's interface, headers and peers included) since the interface came up, as last read. Starts over when the default route moves to another interface.",
	}, func() float64 { return float64(lineSentBytes.Load()) })

	// metricLoadWatermark is each capacity watermark the relay is configured
	// with, by the gauge its reading is exported as (load.go): what a control
	// plane judges a relay's room against, so that it keeps no figure of its
	// own for when a relay is full.
	metricLoadWatermark = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "qumo",
		Subsystem: "relay",
		Name:      "watermark",
		Help:      "A capacity watermark the relay is full at, by resource: egress_kbps (MAX_EGRESS_KBPS), host_cpu_percent (MAX_CPU_PERCENT) and memory_percent (MAX_MEMORY_PERCENT), in the unit of the gauge of that name. An unset watermark has no series.",
	}, []string{"resource"})

	// metricLoadEgressKbps is the rate the host sends at on its line over the
	// last 10 s (load.go).
	metricLoadEgressKbps = promauto.NewGauge(prometheus.GaugeOpts{
		Namespace: "qumo",
		Subsystem: "relay",
		Name:      "egress_kbps",
		Help:      "What the host sends on its line (its default route's interface, headers and peers included), in kbit/s over the last 10 s. NaN while it is not known: until its readings span 10 s, or when the line's counters have not been read for 10 s.",
	})

	// metricLoadMemoryPercent is the share of its memory limit the relay's
	// working set takes, less the heap Go holds free, as the memory watermark
	// is judged by (memory.go).
	metricLoadMemoryPercent = promauto.NewGauge(prometheus.GaugeOpts{
		Namespace: "qumo",
		Subsystem: "relay",
		Name:      "memory_percent",
		Help:      "The relay's working set less the heap Go holds free, in percent of the memory it is killed at (the tightest cgroup memory.max over it, else the host's). NaN while it is not known: without MAX_MEMORY_PERCENT, or when it has not been read for 10 s.",
	})

	// metricLoadHostCPUPercent is how busy the host's CPU was over the last
	// 10 s, as the CPU watermark is judged by (load.go).
	metricLoadHostCPUPercent = promauto.NewGauge(prometheus.GaugeOpts{
		Namespace: "qumo",
		Subsystem: "relay",
		Name:      "host_cpu_percent",
		Help:      "Busy share of the host's CPU, steal included, in percent of all of it over the last 10 s. NaN while it is not known: without MAX_CPU_PERCENT, until the first 10 s, or when the CPU times can't be read.",
	})

	// metricSessionsRefused counts client sessions refused at connect for the
	// relay's own reasons rather than their credential's: full, at its
	// ceiling, and share, full with the session's tenant holding its share
	// (load.go).
	metricSessionsRefused = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "qumo",
		Subsystem: "relay",
		Name:      "sessions_refused_total",
		Help:      "Client sessions refused at connect for the relay's own reasons, by reason (full: a resource at its ceiling, 10% above its watermark; share: full, and the session's tenant holds its equal share).",
	}, []string{"reason"})

	// metricSessionsTotal counts the sessions served, by transport
	// (webtransport, websocket or quic) and class: client (admitted by its
	// credential, or unchecked with auth off) or peer (a relay peer, dialed
	// or dialing).
	metricSessionsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "qumo",
		Subsystem: "relay",
		Name:      "sessions_total",
		Help:      "MoQT relay sessions served, by transport and class.",
	}, []string{"transport", "class"})

	// metricSessionBytes counts the bytes of sessions that have ended, by
	// transport, class and direction (sent, received). A session's bytes are added
	// when it ends, so a long session shows up late; the live rate is in
	// the relay's ingress and egress byte counters.
	metricSessionBytes = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "qumo",
		Subsystem: "relay",
		Name:      "session_bytes_total",
		Help:      "Bytes of ended MoQT relay sessions, by transport, class and direction.",
	}, []string{"transport", "class", "direction"})

	// metricSessionsClosed counts ended sessions by transport, class and reason:
	// closed, dropped (the connection was lost), or what the session's
	// lease ended it for.
	metricSessionsClosed = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "qumo",
		Subsystem: "relay",
		Name:      "sessions_closed_total",
		Help:      "Ended MoQT relay sessions, by transport, class and reason.",
	}, []string{"transport", "class", "reason"})

	// metricAuthRequests counts session admissions by event and result:
	// admitted, refused (401/403), error (it could not be checked), busy
	// (an anonymous session past MaxPendingAnonymous), unchecked (auth
	// off), share (accepted, but its tenant holds its share of a full relay)
	// or full (accepted, but the relay reached a ceiling during the check).
	metricAuthRequests = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "qumo",
			Subsystem: "relay",
			Name:      "auth_requests_total",
			Help:      "Session admission checks, by event and result.",
		},
		[]string{"event", "result"},
	)

	// metricSessionsEnded counts checked sessions the relay ended because of
	// their grant, by reason: refused (a revalidate was refused), or
	// no_credential (an anonymous session that held no grant for its
	// deadline).
	metricSessionsEnded = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "qumo",
		Subsystem: "relay",
		Name:      "sessions_ended_total",
		Help:      "Checked sessions the relay ended because of their grant, by reason.",
	}, []string{"reason"})

	// metricTickets counts the tickets sessions present on Auth Streams, by
	// result: granted, refused (at once, or for too many credentials held),
	// revoked (by a later check), expired, superseded (by a later ticket for
	// its root), error (could not be checked) or not_supported (a session
	// that may present none).
	metricTickets = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "qumo",
		Subsystem: "relay",
		Name:      "tickets_total",
		Help:      "Tickets presented on Auth Streams, by result (granted, refused, revoked, expired, superseded, error, not_supported).",
	}, []string{"result"})

	// metricPeersConnected tracks the number of active outbound relay peer
	// connections managed by maintainPeer.
	metricPeersConnected = promauto.NewGauge(prometheus.GaugeOpts{
		Namespace: "qumo",
		Subsystem: "relay",
		Name:      "peers_connected",
		Help:      "Current number of outbound relay peer connections.",
	})

	// metricBroadcastsActive tracks the number of relay broadcast routes
	// currently registered in the TrackMux (including routes that are
	// draining after being replaced by a better route).
	metricBroadcastsActive = promauto.NewGauge(prometheus.GaugeOpts{
		Namespace: "qumo",
		Subsystem: "relay",
		Name:      "broadcasts_active",
		Help:      "Current number of active relay broadcast routes.",
	})

	// metricSessionRTTMilliseconds tracks the smoothed RTT (in milliseconds) to
	// each MoQT session, labelled by remote address.
	metricSessionRTTMilliseconds = promauto.NewGaugeVec(
		prometheus.GaugeOpts{
			Namespace: "qumo",
			Subsystem: "relay",
			Name:      "session_rtt_ms",
			Help:      "Smoothed round-trip time to each MoQT session in milliseconds.",
		},
		[]string{"remote"},
	)

	// metricSessionEstimatedBitrate tracks the estimated available bandwidth
	// (in bits per second) for each MoQT session, labelled by remote address.
	metricSessionEstimatedBitrate = promauto.NewGaugeVec(
		prometheus.GaugeOpts{
			Namespace: "qumo",
			Subsystem: "relay",
			Name:      "session_estimated_bitrate_bps",
			Help:      "Estimated available bandwidth for each MoQT session in bits per second.",
		},
		[]string{"remote"},
	)

	// metricPeerDialAttempts counts outbound peer dial attempts, labelled by
	// peer address and result ("ok" or "error").
	metricPeerDialAttempts = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "qumo",
			Subsystem: "relay",
			Name:      "peer_dial_attempts_total",
			Help:      "Total number of outbound relay peer dial attempts.",
		},
		[]string{"peer", "result"},
	)

	// metricPeerGoawayReceived counts GOAWAY messages received from upstream
	// peer relays (a migration/drain hint). Labelled by whether a redirect URI
	// was provided. Route/subscription migration is the primary mechanism;
	// GOAWAY is an escape hatch (see issue #280).
	metricPeerGoawayReceived = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "qumo",
			Subsystem: "relay",
			Name:      "peer_goaway_received_total",
			Help:      "GOAWAY messages received from upstream relay peers, by whether a redirect URI was supplied.",
		},
		[]string{"redirect"},
	)

	// metricDialRetriesTotal counts outbound peer dial retries. Each retry
	// is a reconnection attempt after a previous dial or session failure,
	// labelled by the peer address.
	metricDialRetriesTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "qumo",
			Subsystem: "relay",
			Name:      "dial_retries_total",
			Help:      "Total number of outbound peer dial retries.",
		},
		[]string{"peer"},
	)

	// metricRelayIngressBytesTotal counts bytes received from upstream publishers.
	metricRelayIngressBytesTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "qumo",
			Subsystem: "relay",
			Name:      "ingress_bytes_total",
			Help:      "Total bytes received from publishers, keyed by node/broadcast_path/track_name.",
		},
		[]string{"track"},
	)

	// metricRelayEgressBytesTotal counts bytes written to downstream subscribers.
	metricRelayEgressBytesTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "qumo",
			Subsystem: "relay",
			Name:      "egress_bytes_total",
			Help:      "Total bytes sent to subscribers, keyed by node/broadcast_path/track_name, including fan-out.",
		},
		[]string{"track"},
	)

	// metricRouteReplacements counts how many times an existing broadcast route
	// was replaced by a strictly better candidate. The reason label carries the
	// winning dimension from compareRoutes (alive, hops, bitrate, rtt).
	metricRouteReplacements = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "qumo",
			Subsystem: "relay",
			Name:      "route_replacements_total",
			Help:      "Total number of relay broadcast routes replaced by a better route, by winning dimension.",
		},
		[]string{"reason"},
	)

	// metricRouteRejections counts route candidates that were rejected because
	// they were not better than the existing route. The reason label carries the
	// specific rejection cause from compareRoutes.
	metricRouteRejections = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "qumo",
			Subsystem: "relay",
			Name:      "route_rejections_total",
			Help:      "Total number of relay route candidates rejected, by rejection reason.",
		},
		[]string{"reason"},
	)

	// metricRelayRoutesRetained gauges route-election losers currently held as
	// alternates, pending promotion when the active route's announcement ends.
	metricRelayRoutesRetained = promauto.NewGauge(prometheus.GaugeOpts{
		Namespace: "qumo",
		Subsystem: "relay",
		Name:      "routes_retained",
		Help:      "Current number of route-election losers retained as alternates pending incumbent-end recovery.",
	})

	// metricRelayRoutePromotions counts retained alternates promoted to the
	// active route after the incumbent announcement ended.
	metricRelayRoutePromotions = promauto.NewCounter(prometheus.CounterOpts{
		Namespace: "qumo",
		Subsystem: "relay",
		Name:      "route_promotions_total",
		Help:      "Retained alternate routes promoted to active after the incumbent announcement ended.",
	})

	// metricConnSmoothedRTT tracks the QUIC-layer smoothed RTT (ms) for each
	// inbound native-QUIC connection, labelled by remote address.
	// Only populated when the underlying transport exposes ConnectionStats()
	// (i.e. native QUIC; WebTransport connections are skipped).
	metricConnSmoothedRTT = promauto.NewGaugeVec(
		prometheus.GaugeOpts{
			Namespace: "qumo",
			Subsystem: "relay",
			Name:      "conn_smoothed_rtt_ms",
			Help:      "QUIC-layer smoothed RTT for each inbound native-QUIC connection in milliseconds.",
		},
		[]string{"remote"},
	)

	// metricConnPacketLossRate tracks the cumulative packet loss rate
	// (PacketsLost / PacketsSent) for each inbound native-QUIC connection.
	metricConnPacketLossRate = promauto.NewGaugeVec(
		prometheus.GaugeOpts{
			Namespace: "qumo",
			Subsystem: "relay",
			Name:      "conn_packet_loss_rate",
			Help:      "Cumulative packet loss rate (lost/sent) for each inbound native-QUIC connection.",
		},
		[]string{"remote"},
	)

	// metricSubscribersActive tracks the number of currently active MoQT track
	// subscribers.
	metricSubscribersActive = promauto.NewGauge(prometheus.GaugeOpts{
		Namespace: "qumo",
		Subsystem: "relay",
		Name:      "subscribers_active",
		Help:      "Current number of active MoQT track subscribers.",
	})

	metricTrackSubscriptionsActive = promauto.NewGaugeVec(
		prometheus.GaugeOpts{
			Namespace: "qumo",
			Subsystem: "relay",
			Name:      "track_subscriptions_active",
			Help:      "Current downstream subscriptions observed for each broadcast path and track.",
		},
		[]string{"path", "track"},
	)

	metricTrackDistributorReusesTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "qumo",
			Subsystem: "relay",
			Name:      "track_distributor_reuses_total",
			Help:      "Total track subscription requests served by an existing relay distributor.",
		},
		[]string{"path", "track"},
	)

	metricTrackUpstreamRequestsTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "qumo",
			Subsystem: "relay",
			Name:      "track_upstream_requests_total",
			Help:      "Total upstream track subscription requests.",
		},
		[]string{"path", "track"},
	)

	metricTrackUpstreamRequestErrorsTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "qumo",
			Subsystem: "relay",
			Name:      "track_upstream_request_errors_total",
			Help:      "Total failed upstream track subscription requests.",
		},
		[]string{"path", "track"},
	)

	metricTrackUpstreamRequestDuration = promauto.NewHistogramVec(
		prometheus.HistogramOpts{
			Namespace: "qumo",
			Subsystem: "relay",
			Name:      "track_upstream_request_duration_seconds",
			Help:      "Duration of upstream track subscription requests.",
		},
		[]string{"path", "track"},
	)

	// metricSubscriberSkipsTotal counts how many times a subscriber was skipped
	// forward because it fell behind the ring buffer.
	metricSubscriberSkipsTotal = promauto.NewCounter(prometheus.CounterOpts{
		Namespace: "qumo",
		Subsystem: "relay",
		Name:      "subscriber_skips_total",
		Help:      "Total number of times subscribers were skipped forward due to falling behind.",
	})

	// metricGroupsAbortedTotal counts groups that ended early at the relay.
	metricGroupsAbortedTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "qumo",
		Subsystem: "relay",
		Name:      "groups_aborted_total",
		Help:      "Total number of groups that ended early, by reason: limit (past MAX_GROUP_BYTES) or upstream (reset or cut off upstream).",
	}, []string{"reason"})

	// metricEgressGroupResetsTotal counts group streams egress reset because
	// the subscriber's Max Latency expired them or they were past
	// maxLiveGroupStreams (group_expiry.go). quic-go does not report delivery,
	// so streams already delivered are counted too: this is not a loss count.
	metricEgressGroupResetsTotal = promauto.NewCounter(prometheus.CounterOpts{
		Namespace: "qumo",
		Subsystem: "relay",
		Name:      "egress_group_resets_total",
		Help:      "Total number of group streams egress reset because they expired under the subscriber's Max Latency or exceeded the per-subscriber stream cap, including streams already delivered (not a loss count).",
	})

	// metricSubscriberDropsLostTotal counts upstream drop notifications a
	// subscriber never received because the track's drop buffer overwrote them
	// first. Those groups reach the subscriber neither as groups nor as drops.
	metricSubscriberDropsLostTotal = promauto.NewCounter(prometheus.CounterOpts{
		Namespace: "qumo",
		Subsystem: "relay",
		Name:      "subscriber_drops_lost_total",
		Help:      "Total number of upstream drop notifications overwritten before a subscriber could forward them.",
	})

	// metricBufferDepthGroups tracks the number of groups currently held in the
	// track's ring buffer, labelled by track name.
	metricBufferDepthGroups = promauto.NewGaugeVec(
		prometheus.GaugeOpts{
			Namespace: "qumo",
			Subsystem: "relay",
			Name:      "buffer_depth_groups",
			Help:      "Number of groups currently held in the track's ring buffer.",
		},
		[]string{"track"},
	)

	// metricGroupFillsInflight tracks the number of fill goroutines currently
	// running across all trackDistributors. The per-track limit is
	// MaxGroupFillsInFlight, so the total may exceed it when multiple tracks
	// are active simultaneously.
	metricGroupFillsInflight = promauto.NewGauge(prometheus.GaugeOpts{
		Namespace: "qumo",
		Subsystem: "relay",
		Name:      "group_fills_inflight",
		Help:      "Current number of group fill goroutines in flight across all track distributors.",
	})

	// metricSessionRTTHistogram tracks the distribution of RTT for all MoQT sessions.
	metricSessionRTTHistogram = promauto.NewHistogramVec(
		prometheus.HistogramOpts{
			Namespace: "qumo",
			Subsystem: "relay",
			Name:      "session_rtt_seconds",
			Help:      "Distribution of RTT for MoQT sessions in seconds.",
			Buckets:   []float64{.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5},
		},
		[]string{"remote"},
	)

	// metricGroupDeliveryHistogram tracks the time it takes to deliver a full group to a subscriber.
	metricGroupDeliveryHistogram = promauto.NewHistogramVec(
		prometheus.HistogramOpts{
			Namespace: "qumo",
			Subsystem: "relay",
			Name:      "group_delivery_seconds",
			Help:      "Time taken to deliver a complete group to a subscriber in seconds.",
			Buckets:   prometheus.DefBuckets,
		},
		[]string{"track"},
	)

	// metricSubscribeErrorsTotal counts how many times a MoQT subscription
	// request failed, labelled by error code.
	metricSubscribeErrorsTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "qumo",
			Subsystem: "relay",
			Name:      "subscribe_errors_total",
			Help:      "Total number of MoQT subscription errors.",
		},
		[]string{"code"},
	)

	// metricSubscribeRedirectCacheHitsTotal counts subscriptions answered
	// with a redirect the relay remembered, without asking the publisher.
	// They count in metricSubscribeRedirectsTotal too.
	metricSubscribeRedirectCacheHitsTotal = promauto.NewCounter(
		prometheus.CounterOpts{
			Namespace: "qumo",
			Subsystem: "relay",
			Name:      "subscribe_redirect_cache_hits_total",
			Help:      "Total number of subscriptions answered with a cached publisher redirect.",
		},
	)

	// metricSubscribeRedirectsTotal counts subscriptions whose publisher
	// answered with a redirect, by what the relay did with it: passed it on,
	// refused one to another relay, or could not pass it on (the subscriber
	// does not follow redirects).
	metricSubscribeRedirectsTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "qumo",
			Subsystem: "relay",
			Name:      "subscribe_redirects_total",
			Help:      "Total number of subscriptions a publisher redirected, by result: passed, refused, not_passed.",
		},
		[]string{"result"},
	)

	// metricSessionRTTP95Seconds reports the 95th-percentile RTT across active
	// MoQT sessions reporting positive RTT over the last stats sweep. NaN when
	// no active session reports a positive RTT.
	metricSessionRTTP95Seconds = promauto.NewGauge(prometheus.GaugeOpts{
		Namespace: "qumo",
		Subsystem: "relay",
		Name:      "session_rtt_p95_seconds",
		Help:      "95th-percentile RTT in seconds across active MoQT sessions over the last stats sweep. NaN while no active session reports a positive RTT.",
	})

	// metricConnPacketLossRatio reports the packet-weighted cumulative packet
	// loss ratio (sum(PacketsLost) / sum(PacketsSent)) across active inbound
	// native-QUIC connections over the last stats sweep. NaN when total
	// PacketsSent is 0.
	metricConnPacketLossRatio = promauto.NewGauge(prometheus.GaugeOpts{
		Namespace: "qumo",
		Subsystem: "relay",
		Name:      "conn_packet_loss_ratio",
		Help:      "Packet-weighted cumulative packet loss ratio across active native-QUIC connections over the last stats sweep. NaN while total sent packets is zero.",
	})
)

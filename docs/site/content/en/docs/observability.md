---
title: Observability
description: Health checks, Prometheus metrics, pprof, and the qumo doctor command.
weight: 4
---

The relay's HTTP port (same port as QUIC/MoQT — `RELAY_ADDR`, default
`:4433`) serves these endpoints alongside the MoQT WebTransport handler:

| Path | Purpose |
|---|---|
| `/health` | Health/status probe |
| `/routes` | Current broadcast paths and selected upstream route details |
| `/metrics` | Prometheus metrics |
| `/debug/pprof/*` | Runtime profiling (opt-in via `RELAY_PPROF=1`) |

```bash
curl http://localhost:4433/health
curl http://localhost:4433/routes
curl http://localhost:4433/metrics
```

`/routes` is a point-in-time JSON snapshot for incident investigation. It
reports each active broadcast path, its selected upstream source, hop count,
announcement time, upstream RTT estimate, estimated bitrate, and route update
time. It is
intentionally separate from `/metrics`: Prometheus remains the source for
time-series dashboards and alerts, while `/routes` exposes the current
path-to-route mapping.

Example response:

```json
{
  "timestamp": "2026-09-17T00:00:12.345Z",
  "uptime": "2h14m8.2s",
  "live": true,
  "ready": true,
  "paths": [
    {
      "path": "/live/camera",
      "active": true,
      "announced_at": "2026-09-16T23:58:01.120Z",
      "hops": 2,
      "rtt_ms": 18,
      "bitrate_bps": 4500000,
      "source": "hub-a:4433",
      "last_updated": "2026-09-17T00:00:10.901Z"
    }
  ]
}
```

An empty `paths` array means that the relay is healthy but has no active
broadcast route at the time of the request. The snapshot is local to the
relay; it is not a cluster-wide route inventory.

## Prometheus metrics

All metrics are under the `qumo_relay_` prefix.

### Sessions & connections

| Metric | Type | Description |
|---|---|---|
| `qumo_relay_sessions_active` | Gauge | Current number of active MoQT relay sessions. |
| `qumo_relay_full` | Gauge | 1 while the relay is full: client sessions, egress or host CPU at their watermark (`MAX_CLIENT_SESSIONS`, `MAX_EGRESS_KBPS`, `MAX_CPU_PERCENT`), until back down to 90% of it. |
| `qumo_relay_egress_kbps` | Gauge | Media sent to subscribers, clients and peers alike, in kbit/s over the last 10 s: what `MAX_EGRESS_KBPS` is checked against. |
| `qumo_relay_host_cpu_percent` | Gauge | Busy share of the host's CPU, steal included, in percent of all of it over the last 10 s: what `MAX_CPU_PERCENT` is judged by. `NaN` while it is not known: without that set, until the first 10 s, or when the CPU times can't be read (the watermark is then off, and the relay logs it). |
| `qumo_relay_sessions_refused_total{reason}` | Counter | Client sessions refused at connect for the relay's own reasons: `full`, at its ceiling (10% above a watermark). |
| `qumo_relay_cert_reloads_total{cert,result}` | Counter | Certificate files read anew (`cert`: `public` for `CERT_FILE`, `peer` for `PEER_CERT_FILE` and `CA_FILE`): `ok` when taken, `error` when refused and the certificate in use kept, counted at every read that fails (the log says so once per distinct error). Files that hold what is in use count nothing. |
| `qumo_relay_cert_not_after_seconds{cert}` | Gauge | When the certificate in use expires, in unix seconds (`public`, `peer`; unset without a peer identity). Alert on this, not on reload errors ([Certificate renewal]({{< relref "deployment/tls" >}}#certificate-renewal)). |
| `qumo_relay_sessions_total{transport,class}` | Counter | Sessions served, by transport (`webtransport`, `websocket` or `quic`) and class: `client` (admitted by its credential, or unchecked with auth off) or `peer` (admitted by a peer certificate: another relay, or anything else given one, such as an HLS egress). Peers run over `quic`. |
| `qumo_relay_sessions_closed_total{transport,class,reason}` | Counter | Ended sessions, by transport, class and reason: `closed`, `dropped` (the connection was lost), or what the session's lease ended it for. |
| `qumo_relay_session_bytes_total{transport,class,direction}` | Counter | Bytes of ended sessions, by transport, class and direction (`sent`, `received`). Added when a session ends. Traffic between relays is `class="peer"`, along with that of anything else holding a peer certificate; what clients sent and received is `class="client"`. |
| `qumo_relay_subscribers_active` | Gauge | Current number of active MoQT track subscribers. |
| `qumo_relay_track_subscriptions_active{path,track}` | Gauge | Current downstream subscriptions observed for a broadcast path and track. |
| `qumo_relay_track_distributor_reuses_total{path,track}` | Counter | Track subscription requests served by an existing relay distributor. |
| `qumo_relay_track_upstream_requests_total{path,track}` | Counter | Upstream track subscription requests started by the relay. |
| `qumo_relay_track_upstream_request_errors_total{path,track}` | Counter | Failed upstream track subscription requests. |
| `qumo_relay_track_upstream_request_duration_seconds{path,track}` | Histogram | Duration of upstream track subscription requests. |
| `qumo_relay_session_rtt_ms{remote}` | Gauge | Smoothed RTT to each MoQT session, in ms. |
| `qumo_relay_session_rtt_seconds{remote}` | Histogram | Distribution of session RTT. |
| `qumo_relay_session_estimated_bitrate_bps{remote}` | Gauge | Estimated available bandwidth per session. |
| `qumo_relay_conn_smoothed_rtt_ms{remote}` | Gauge | QUIC-layer smoothed RTT (native QUIC connections only; WebTransport connections are skipped since the transport doesn't expose `ConnectionStats()`). |
| `qumo_relay_conn_packet_loss_rate{remote}` | Gauge | Cumulative packet loss rate (lost/sent) for native QUIC connections. |

Track labels are derived from observed broadcast requests and are intentionally
limited to the broadcast path and track name. Subscriber IDs, session IDs, and
remote addresses are not labels, avoiding unbounded per-subscriber series.

Example `/metrics` output for one observed track:

```text
# HELP qumo_relay_track_subscriptions_active Current number of downstream subscriptions observed for each broadcast path and track.
# TYPE qumo_relay_track_subscriptions_active gauge
qumo_relay_track_subscriptions_active{path="/live/camera",track="video"} 3
# HELP qumo_relay_track_distributor_reuses_total Total track subscription requests served by an existing relay distributor.
# TYPE qumo_relay_track_distributor_reuses_total counter
qumo_relay_track_distributor_reuses_total{path="/live/camera",track="video"} 12
# HELP qumo_relay_track_upstream_requests_total Total upstream track subscription requests.
# TYPE qumo_relay_track_upstream_requests_total counter
qumo_relay_track_upstream_requests_total{path="/live/camera",track="video"} 1
# HELP qumo_relay_track_upstream_request_errors_total Total failed upstream track subscription requests.
# TYPE qumo_relay_track_upstream_request_errors_total counter
qumo_relay_track_upstream_request_errors_total{path="/live/camera",track="video"} 0
# HELP qumo_relay_track_upstream_request_duration_seconds Duration of upstream track subscription requests.
# TYPE qumo_relay_track_upstream_request_duration_seconds histogram
qumo_relay_track_upstream_request_duration_seconds_sum{path="/live/camera",track="video"} 0.042
```

`track_upstream_requests_total` counts upstream `Subscribe` calls, not every
downstream request. Concurrent downstream requests that share one in-flight
upstream setup are deduplicated.

### Peer mesh

| Metric | Type | Description |
|---|---|---|
| `qumo_relay_peers_connected` | Gauge | Current number of outbound relay peer connections. |
| `qumo_relay_peer_dial_attempts_total{peer,result}` | Counter | Outbound peer dial attempts (`result` = `ok`/`error`). |
| `qumo_relay_dial_retries_total{peer}` | Counter | Outbound peer dial retries after a failure. |
| `qumo_relay_peer_goaway_received_total{redirect}` | Counter | GOAWAY messages received from upstream peers, by whether a redirect URI was supplied. |

### Routes & broadcasts

| Metric | Type | Description |
|---|---|---|
| `qumo_relay_broadcasts_active` | Gauge | Current number of active relay broadcast routes. |
| `qumo_relay_route_replacements_total` | Counter | Existing routes replaced by a strictly better candidate. |
| `qumo_relay_route_rejections_total{reason}` | Counter | Route candidates that did not displace the existing route, by reason. Includes candidates that were better but not by the hysteresis margin — see [Peer topology]({{< relref "deployment/peer-topology" >}}#route-election). |
| `qumo_relay_routes_retained` | Gauge | Route-election losers currently held as alternates, pending promotion. |
| `qumo_relay_route_promotions_total` | Counter | Retained alternates promoted to active after the incumbent's announcement ended. |

### Traffic & buffers

| Metric | Type | Description |
|---|---|---|
| `qumo_relay_ingress_bytes_total{track}` | Counter | Bytes received from publishers. |
| `qumo_relay_egress_bytes_total{track}` | Counter | Bytes sent to subscribers, including fan-out. |
| `qumo_relay_buffer_depth_groups{track}` | Gauge | Groups currently held in the track's ring buffer. |
| `qumo_relay_group_fills_inflight` | Gauge | Fill goroutines currently running across all track distributors. |
| `qumo_relay_group_delivery_seconds{track}` | Histogram | Time to deliver a complete group to a subscriber. |
| `qumo_relay_subscriber_skips_total` | Counter | Subscribers skipped forward after falling behind the ring buffer. |
| `qumo_relay_subscriber_drops_lost_total` | Counter | Upstream drop notifications a subscriber never received because newer ones overwrote them first. |
| `qumo_relay_subscribe_errors_total{code}` | Counter | Failed subscription requests, by error code. |

## `qumo doctor`

Read-only: explains the relay's *effective* runtime configuration, and why —
it changes nothing.

```bash
qumo doctor
```

```
qumo doctor — effective runtime configuration

GC target (garbage collector)
  Inputs:
    GOGC        = (unset)
    RELAY_GOGC  = (unset)
    GOMEMLIMIT  = (unset)
  Effective:    100%  (source: runtime default)
  Why:          neither GOGC nor RELAY_GOGC is set; the relay leaves the runtime
                default (100) in place. Set RELAY_GOGC on high-fan-out hosts to
                lift the session ceiling.
  Guidance:     A fan-out relay's goroutine stacks dominate RSS, so GC-scan CPU
                grows with session count and becomes the ceiling. On big-memory
                hosts pushing >15K sessions, set RELAY_GOGC (600-1600 reached
                ~18-20K on an 8-core host). GOGC always overrides. Do not set
                GOMEMLIMIT for this workload.
```

See [Configuration → Capacity]({{< relref "configuration" >}}#capacity) for
the underlying variables.

## pprof

Opt-in via `RELAY_PPROF=1`, exposing `net/http/pprof` at `/debug/pprof/`. Off
by default — pprof exposes runtime internals (heap object graphs, goroutine
stacks), so enable it only on a trusted/loopback interface.

```bash
RELAY_PPROF=1 qumo relay
go tool pprof http://localhost:4433/debug/pprof/profile?seconds=30
go tool pprof http://localhost:4433/debug/pprof/heap
```

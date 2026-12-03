---
title: Configuration
description: Environment variables and flags for configuring the qumo relay.
weight: 2
---

Apart from `--role`, qumo is configured entirely through **environment
variables** — there is no config file. This page groups every variable by
concern.

Set them however your platform prefers — inline, an env file, systemd's
`EnvironmentFile=`, or Docker's `--env-file`:

```bash
RELAY_NAME=relay-tokyo qumo relay          # inline
set -a && . ./relay.env && set +a          # from a file you wrote
qumo relay
```

## Server

| Variable | Default | Description |
|---|---|---|
| `RELAY_ADDR` | `:4433` | Bind address (QUIC/MoQT). Dual-stack — binds both IPv4 and IPv6, so `localhost` works on hosts where it resolves to `::1` (e.g. Windows). Also serves HTTP health/metrics on the same port. |
| `CERT_FILE` / `KEY_FILE` | `certs/server.crt` / `certs/server.key` | TLS certificate and key. Required — the relay exits at startup if it can't load them. Re-read about once a minute while it runs: a renewed pair is presented from the next handshake on, with no restart ([Certificate renewal]({{< relref "deployment/tls" >}}#certificate-renewal)). |

The node's **topology role** is a CLI flag, not an env var. It is an
operator-facing label logged at startup for visibility only — it does not
affect which peers are dialed (see `PEERS` below):

```bash
qumo relay --role hub    # or "edge"; omit for a standalone / flat relay
```

## Node identity

| Variable | Default | Description |
|---|---|---|
| `RELAY_NAME` | `relay-<hostname>` | Human-readable node identifier. |

## Peers

| Variable | Default | Description |
|---|---|---|
| `PEERS` | (empty) | Comma-separated relays to dial: `ip:port`, `host:port`, or an SRV name without a port (below). The node relays their announcements. Needs `CA_FILE` and a peer identity (below). |

A `PEERS` entry takes one of three forms:

- **`ip:port`** is dialed as it is.
- **`host:port`**: the host is resolved to all its addresses (A and AAAA) and
  every address is dialed at the port, so a DNS name for a group of relays
  (`hubs.example.com:4433`, a Kubernetes headless service, a Docker network
  alias) connects to each of them.
- **A name without a port** is an SRV name, looked up as written
  (`_moqt._udp.hubs.example.com`, or a service name a DNS server answers SRV
  for directly). Every target is resolved and dialed at its record's port.
  Priority and weight choose among targets, and a relay peers with all of
  them, so both are ignored.

Literal addresses are dialed at once, and the names are looked up together.
Names are resolved again every 30 s, as gRPC's and Envoy's DNS resolvers do:
an address that joins a name's answer is dialed, and one that leaves it is
dropped, its session closed without error. A lookup that fails, or that
answers no address, keeps the name's last answer and is logged, so a DNS
outage drops no peer; an SRV target whose own lookup fails keeps its last
addresses while the others are updated. A name that has never resolved is
retried sooner, with backoff from 1 s up to the interval. A relay that
finds its own address in an answer drops that session once and doesn't dial
the address again while it stays in the answer. The relay takes each DNS
answer as the full set of a name's peers, so a DNS server that returns only
some of a name's records (Route 53 multivalue answers, Consul's
`a_record_limit`) makes peers come and go.

An address is retried with backoff for as long as it is in the answer (a
literal one, for as long as the relay runs), so name peers by addresses they
listen on: `localhost` resolves to `::1` as well, and a relay bound to
`127.0.0.1` leaves that dial warning forever. A peer that stops cleanly
(SIGINT, GOAWAY) is re-dialed at once; one that vanishes without closing is
noticed after the QUIC idle timeout, 60 s. See
[Deployment → Peer topology]({{< relref "deployment/peer-topology" >}}) for
how they fit together, and [Deployment → Nomad]({{< relref "deployment/nomad" >}})
for a worked example of giving relays stable addresses on Nomad.

## Peer trust (optional)

Relays authenticate each other with mutual TLS under a CA of yours, the
**relay CA**. A relay's peer identity is a certificate that CA issued, separate
from the public certificate it serves browsers: different credentials, different
trust. `PEERS` only says whom to dial; identity comes from the certificates.

| Variable | Default | Description |
|---|---|---|
| `CA_FILE` | (empty) | PEM certificate of the relay CA. A native-QUIC session whose client certificate it verifies, and that carries the peering name, is a **relay peer**: served without a credential, checked for nothing. A certificate without the name grants nothing. Unset: no session is a peer. |
| `PEER_CERT_FILE` / `PEER_KEY_FILE` | (empty) | This relay's peer identity: a certificate `CA_FILE` issued for the peering name, usable for client and server authentication. Set together, and only with `CA_FILE`. It is presented to the relays this one dials and to the relays that dial it. |

The four valid settings:

- nothing: a standalone relay;
- `CA_FILE` alone: a session with a peer certificate from the CA is a peer (the HLS egress can connect that way), but this relay has no peer identity: it dials no peer and no relay can dial it;
- `CA_FILE` and a peer identity: this relay accepts peers but dials none;
- all three with `PEERS`: full peering.

These files are re-read about once a minute too, like `CERT_FILE` ([Certificate renewal]({{< relref "deployment/tls" >}}#certificate-renewal)).

The relay refuses to start with only one of the two peer files, a peer identity without `CA_FILE`, `PEERS` without all three, or a peer certificate the CA didn't issue, that lacks the peering name, or that isn't valid. A browser is never asked for a certificate.

See [Deployment → TLS & mTLS]({{< relref "deployment/tls" >}}).

## Graceful migration / GOAWAY (optional)

| Variable | Default | Description |
|---|---|---|
| `GOAWAY_REDIRECT_URI` | (empty) | Escape-hatch mobility primitive: on shutdown, redirect clients/peers to a successor relay. Route/subscription migration (make-before-break) is the primary mechanism — set this only when you also want graceful-shutdown redirects. |

## Capacity

| Variable | Default | Description |
|---|---|---|
| `GROUP_CACHE_SIZE` | `8` | Completed groups each track's ring retains for late/backfill subscribers. Raise to absorb longer subscriber startup lag, at the cost of per-track memory. |
| `MAX_GROUP_BYTES` | `67108864` | Memory one group may take in the cache (64 MiB). A group past it is aborted: the relay stops reading it and resets its streams (`qumo_relay_groups_aborted_total{reason="limit"}`). A frame is charged at least `FRAME_CAPACITY`. |
| `FRAME_CAPACITY` | `1500` | Frame buffer capacity in bytes (roughly one network MTU). |
| `MAX_CLIENT_SESSIONS` | `0` | Client sessions at which the relay is full (`qumo_relay_full`): a control plane that reads it offers the relay last. From 10% above it (rounded up) the relay refuses new client sessions at connect. Relay peers are never refused. `0` is no limit. |
| `MAX_EGRESS_KBPS` | `0` | Egress rate in kbit/s (media sent to subscribers, clients and peers alike, over the last 10 s) at which the relay is full, with the same ceiling 10% above it. It counts everything the relay sends, peers included, since they share its line: past the ceiling the relay takes no more clients, whatever is sending. Set a hub's below an edge's, so that a hub busy feeding its edges sends new clients to them. `0` is no limit. |
| `MAX_CPU_PERCENT` | `0` | Busy share of the host's CPU, in percent of all of it over the last 10 s, at which the relay is full, with the same ceiling 10% above it. It bounds what the line does not: streams small enough (audio) to fill the CPU first. It counts the whole host, other processes and the time a hypervisor gave to other guests (steal) included, and in a container that is the machine's CPU, not the container's share. At most `90`; `0` is no limit. Linux only: where the CPU times can't be read, a relay with it set does not start (`qumo doctor` says so). |
| `RELAY_UDP_RCVBUF` | `262144` | UDP receive buffer (`SO_RCVBUF`) for the relay's QUIC listener socket. Raise on deployments pushing beyond ~15K concurrent sessions in burst. Set to `0` to use the unmodified OS default. |
| `RELAY_GOGC` | (unset) | GC target percentage. Opt-in: if unset (and `GOGC` is unset), the Go runtime default (100) is used. A fan-out relay's goroutine stacks dominate RSS, so GC-scan CPU grows with session count; `RELAY_GOGC=600..1600` reached ~18–20K sessions on an 8-core host. `GOGC` (the runtime's own env var) always wins if set. Do **not** use `GOMEMLIMIT` for this workload — it forces constant GC and collapses throughput. |

Run `qumo doctor` to see the effective GC target, which input won, and why —
read-only, it changes nothing. See [Observability]({{< relref "observability" >}}).

## QUIC transport (optional)

Every command that listens or dials over QUIC reads these: `relay`, `funnel`, `hls`, `rtmp`, `rtsp`, `loadgen` and `seed-moq`. Unset, each keeps the default shown.

- **Listeners** take all of them: the relay, the funnel's own MoQT listener, and the MoQT origin of `rtmp`, `rtsp` and `seed-moq`.
- **Sessions a command dials** take them too, for a `moqt://` URL (native QUIC) and for an `https://` one (WebTransport): the relay's peers, the funnel's and the HLS egress's `RELAY_URL`, and `loadgen`.
- **The keep-alive period and the idle timeout** default to `10s` and `60s` in the relay. In the other commands they are quic-go's: no keep-alive, and `30s`. In `loadgen`, `--keepalive` and `--idle-timeout` set them, and a flag on the command line wins over the environment.
- **The relay's WebSocket sessions** take some too, as the last column says.

| Variable | Default | Description | WebSocket sessions |
|---|---|---|---|
| `QUIC_INITIAL_PACKET_SIZE` | `1280` (quic-go) | UDP payload, in bytes, a connection starts with, `1200` to `1452`. With the IP and UDP headers a `1280`-byte payload is a 1308-byte IPv4 packet, sent with "don't fragment", so it does not pass a path whose MTU is 1280: Tailscale and some other VPNs and tunnels, or an IPv6 link at the minimum MTU. The handshake then never completes. Set `1200`, the smallest QUIC allows, on such a path. Path MTU discovery raises the size again once the connection is up. | No |
| `QUIC_PMTUD` | `on` | A switch (`1`, `true`, `yes`, `on`, or `0`, `false`, `no`, `off`). Off turns path MTU discovery off, which keeps packets at the initial size for the life of the connection. | No |
| `QUIC_KEEPALIVE` | `10s` in the relay, or half the idle timeout if less | How often an idle connection is kept alive: `1ms` or more, and at most half of `QUIC_IDLE_TIMEOUT`, since quic-go pings no less often than that. `0` sends no keep-alives. | Yes. Without pings a WebSocket session has no round-trip time, and a proxy may close it while idle |
| `QUIC_IDLE_TIMEOUT` | `60s` in the relay | A connection silent for this long is closed, `1ms` or more. There is no "never": `0` is refused. A peer may announce a shorter timeout, and the shorter one applies. | Yes |
| `QUIC_HANDSHAKE_IDLE_TIMEOUT` | `5s` (quic-go) | A handshake silent for this long is given up, `1ms` or more. | Yes |
| `QUIC_STREAM_RECEIVE_WINDOW` | `524288` (quic-go) | Bytes a peer may send on one stream before the relay has read any. | Yes |
| `QUIC_MAX_STREAM_RECEIVE_WINDOW` | `6291456` (quic-go) | Upper bound the per-stream window grows to. No less than the initial window in effect: the window starts there and never shrinks. | No |
| `QUIC_CONNECTION_RECEIVE_WINDOW` | `786432` (quic-go) | Bytes a peer may send on a whole connection before the relay has read any. | Yes |
| `QUIC_MAX_CONNECTION_RECEIVE_WINDOW` | `15728640` (quic-go) | Upper bound the per-connection window grows to. No less than the initial window in effect. | No |

Durations are written as Go durations (`10s`, `2m`); windows as whole numbers of bytes, `1` or more. Space around a value is ignored.

A value outside what is described stops the command at startup with a message naming the variable, where quic-go would have clamped it, read it as its own default, or panicked on the first handshake. What quic-go adjusts while a connection runs is not checked: it never times out or pings faster than a few probe timeouts allow.

Each command logs the `QUIC_*` variables it found at startup, so a setting that did not reach the process shows by its absence.

The number of streams a peer may open is not a setting. The relay relies on quic-go's limit as backpressure, and raising it removes that.

## Profiling

| Variable | Default | Description |
|---|---|---|
| `RELAY_PPROF` | (unset) | Opt-in `net/http/pprof` endpoints (`/debug/pprof/...`) alongside `/metrics`, with the block and mutex profiles recording (about one sample per 10 µs blocked, 1 in 10 contended locks). Off by default — enable only on a trusted/loopback interface. |

{{< callout type="warning" >}}
`RELAY_PPROF` is checked for **emptiness, not truthiness**: any non-empty value
enables pprof, including `RELAY_PPROF=0` and `RELAY_PPROF=false`. To keep it
off, leave the variable **unset** — do not set it to `0`, which switches
profiling *on* and exposes heap object graphs and goroutine stacks on the
relay's HTTP port.
{{< /callout >}}

## CORS — WebTransport origin check

| Variable | Default | Description |
|---|---|---|
| `CORS_ALLOWED_ORIGINS` | (unset) | Origins permitted to open WebTransport sessions to `qumo relay`, `qumo rtmp`, and `qumo rtsp`/`rtsp-push`. Comma-separated. `*` allows any origin; `same-host` allows any port on the request's own host. If unset, only same-origin and headerless (non-browser) clients are accepted. |

## WebSocket fallback

WebTransport does not work on WebKit: a session stalls after about 7,600 streams or 16 MB ([WebKit bug 319818](https://bugs.webkit.org/show_bug.cgi?id=319818)), and every browser on iOS is WebKit. So the relay also takes WebSocket upgrades on its client endpoint (`/`) and serves them as MoQ sessions over [QMux](https://www.ietf.org/archive/id/draft-ietf-quic-qmux-02.html), with TLS on `RELAY_ADDR`'s own TCP port. It is on by default.

The application chooses the transport: `@qumo/moq`'s `connect` uses WebTransport unless it is told `transport: "websocket"`, and does not switch by itself. For the browsers that need it:

```ts
import { connect, isWebKit } from "@qumo/moq";

const transport = isWebKit(navigator.userAgent) ? "websocket" : "webtransport";
const session = await connect("https://relay.example.com:4433/…", { transport });
```

The WebSocket is dialed at the address `connect` was given: `https://relay.example.com:4433/…` is reached as `wss://relay.example.com:4433/…`.

| Variable | Default | Description |
|---|---|---|
| `WS_PORT` | `RELAY_ADDR`'s port | The TCP port WebSocket upgrades are taken on with TLS, on `RELAY_ADDR`'s host and with `CERT_FILE` and `KEY_FILE`. A port, not an address. The TLS side takes WebSocket upgrades and nothing else (anything else gets `426`). `0` serves no TLS: upgrades then arrive in plain HTTP only, for a proxy or a load balancer that terminates TLS. |
| `WS_ENABLE` | `1` | `0` takes no WebSocket upgrades at all. |

**One TCP port, two protocols.** `RELAY_ADDR`'s TCP port has always served plain HTTP: health, status and metrics. It now serves TLS as well, and tells the two apart by a connection's first byte, so both keep working: `http://relay:4433/health` as before, and `wss://relay:4433/…` for clients. Open the port for TCP wherever it is open for UDP.

**A port of its own.** With `WS_PORT` set to another port, the TLS side moves there and `RELAY_ADDR`'s port is plain HTTP only. A client is then told where: `@qumo/moq`'s `webSocketURL` option. Without it, a client that asks for WebSocket finds none at the relay's address, and fails to connect.

A WebSocket session is admitted exactly as a WebTransport one: the same paths, the same credential in the URL (`wss://relay.example.com/…?jwt=…`), the same grant and the same revalidation. Sessions on every transport share tracks, so a publisher on one reaches subscribers on the others.

**A refused WebSocket client is told so in the session, not in the handshake.** A browser hides the HTTP status of a failed WebSocket handshake from the page, which could then not tell a refusal from a relay it cannot reach. So the relay completes the upgrade and closes the session at once with the MoQ `Unauthorized` code and a reason: `refused` for a credential it does not accept, `unavailable` when it could not check one just now. A WebTransport client still gets `401`, `403` or `503`.

**Behind a proxy, the remote address is the proxy's.** With TLS in front of `RELAY_ADDR`'s port, connect and end reports and the relay's logs carry the proxy's address for every WebSocket session that comes through it: the relay reads no forwarding header. A session over the relay's own TLS has the client's own.

`CORS_ALLOWED_ORIGINS` applies to WebSocket upgrades too, and there it is the only origin check: browsers do not apply CORS to WebSocket.

Over WebSocket everything shares one TCP connection. A lost segment delays every stream behind it, and there are no datagrams. A publisher that sends one group per audio frame still works, but groups that carry several frames cost less.

## Session auth (optional)

A client puts its credential in the connect URL: `https://relay.example.com/…?jwt=…` over WebTransport, or `moqt://relay.example.com/…?jwt=…` over native QUIC. Or it connects with none, and presents its tokens on the session's Auth Stream: such a session that holds no grant for 10 s is closed, and at most 1024 of them that hold none yet are open at once ([anonymous sessions](../cli/auth/#tickets-on-the-relay)). **The relay verifies the credential itself, against a key set** (`QUMO_AUTH_KEYS`); no other process is involved.

Without a key set, auth is off: the relay admits every session unchecked and logs a warning at startup, the right setting for local development and for a relay that is open on purpose.

| Variable | Default | Description |
|---|---|---|
| `QUMO_AUTH_KEYS` | (unset) | The key set: a JWK Set of Ed25519 public keys, what [`qumo auth keygen`](../cli/auth/#keygen) writes. Its form says where it is: an `https://` URL (or `http://` on a loopback host only) is downloaded about every 30 s (±10%, so relays restarted together spread out) with `If-None-Match`; a path or a `file://` URL is a file, re-read when it changes. Any other scheme is refused at startup. |
| `QUMO_AUTH_KEYS_CACHE` | (unset: no cache) | A file the relay keeps the last downloaded key set in, and loads at startup, so a relay that restarts while the key-set URL can't be reached still has its keys. For a key-set URL only. |
| `QUMO_RELAY_TOKEN` | (unset) | Sent as a bearer token to a key-set URL and to `QUMO_USAGE_URL`. With a peer identity (`PEER_CERT_FILE`, an ECDSA key) those requests are also signed with it: `X-Relay-Certificate` (base64 of the certificate's PEM), `X-Relay-Timestamp` (unix seconds) and `X-Relay-Signature`, the key's ECDSA signature (ASN.1, base64) over SHA-256 of `qumo-relay-request`, the method, the request URI (path and query), the timestamp and the hex SHA-256 of the body, one per line. A retry is signed again. A 401 is logged with the server's `Date` beside the local time, since a receiver refuses a signature more than a few minutes off its clock. |
| `QUMO_USAGE_URL` | (unset: no reports) | Where the relay reports each verified session's usage (below). Needs a key set. |

**Relay peers are never checked:** sessions whose client certificate `CA_FILE` verifies and that carries the peering name, and peers this relay dials (`PEERS`). A session whose certificate `CA_FILE` verifies without the name is a client like any other, and needs a credential ([Peer trust](#peer-trust-optional)).

### Verifying against a key set
A credential is a token your app signs with its own key, using the Go package [`github.com/qumo-dev/qumo/token`](../cli/auth/) (or `qumo auth token` while testing). The relay admits a session when, in order: the token's header carries no `crit`, its `alg` is EdDSA and its `kid` is in the key set; the signature verifies; its claims are either a `root` with path patterns per action (`publish`, `subscribe`, `create`, `post`, `redact`) and an optional `sub`, or a `path_auth` (never both), with `iat`, `nbf`, `exp` and an optional `jti`; the times hold, with 60 s leeway and a lifetime of at most an hour; **its `root` lies at or beneath its key's `prefix`**; and every pattern parses. A `path_auth` claim, as other MoQ implementations sign it, is read as the grant it amounts to ([what a token grants](../cli/auth/#what-a-token-grants)). The session is then granted the token's root and its `publish` and `subscribe` patterns, as they are: it may announce a broadcast a `publish` pattern matches, and subscribe to any track of a broadcast a `subscribe` pattern matches, for as long as [below](#credential-expiry-and-live-sessions) describes, and add what [tickets](../cli/auth/#tickets-on-the-relay) signed by the same key grant. A token of no patterns admits a session that may do nothing until a ticket grants it.

Besides the standard JWK members, the relay reads `prefix` and `pause` on each key. A server writes them with Go's `token.MarshalKeySet` (a `token.Key` with its `Prefix` and `Pause`) rather than by hand:

```json
{"keys": [{"kty": "OKP", "crv": "Ed25519", "x": "…", "kid": "…", "prefix": "/acme/app/", "pause": ["publish"]}]}
```

- **`prefix`** confines the key to a directory, `/acme/app/` (a bare `acme/app` reads the same; unset or `/` confines nothing): the `root` of a token signed with it must lie at or beneath it, and every pattern lies beneath the root, so the token grants nothing of another tenant.
- **`"pause": ["publish"]`** starts no new sessions that may publish a broadcast (a credential with a `publish` pattern, which a `path_auth` `pub` amounts to), and a funnel creates no track with it (a `create` pattern), not even one that exists; the key's other funnel requests still pass, for example while the key's owner is at a limit on broadcasts. Sessions that only subscribe still start, including a viewer that may `post` (it writes into a track the app made at a funnel, publishing no broadcast of its own), and live sessions continue: a pause stops what is new, not what is on air. A session that has been granted what may publish renews its grant with a fresh ticket under the paused key; one that never published is refused a ticket that may. To cut a key's live sessions off, remove the key from the set. `"publish"` is the only thing a key can pause; any other entry in `pause` makes the set invalid, so a misspelled entry can't leave a key unpaused. Member names are case-sensitive and, as JWK prescribes, a member the relay doesn't know is ignored: a misspelled member *name* (`"paused"`, `"Pause"`) pauses nothing. A key naming a member twice makes the set invalid.
- **`"publish": false`**, the earlier spelling of `"pause": ["publish"]`, is no longer read: like any member the relay doesn't know, it is ignored, so write `"pause": ["publish"]`.

**Live sessions are re-checked every 30 s** against the current set: a session whose key has left the set ends, with MoQ `0x2` (Unauthorized), so removing a key cuts its sessions off within about a minute at worst (one refresh plus one re-check), about 30 s on average. If the set can't be refreshed, the relay keeps the last one and logs an error; after 6 hours without a refresh it admits no new sessions, while live ones continue. Before the first successful load it admits nothing. With `QUMO_AUTH_KEYS_CACHE` set, the last downloaded set is loaded at startup, and its age counts toward the 6 hours, so a restart doesn't extend how long an old set is trusted. A key set *file* that can't be read stops the relay at startup, rather than leaving it running and refusing everyone.

### Credential expiry and live sessions
A token's `exp`, `nbf` and `iat` are checked when a session starts, and its **grant lasts until its `exp`** (with the 60 s leeway), whether the token connected the session or was presented on it as a [ticket](../cli/auth/#tickets-on-the-relay). The session outlives the grant: once it lapses, the session may do nothing more until a fresh token presented on its Auth Stream grants it again, so a client keeps its session, and its audio, across any number of short-lived tokens without reconnecting.

- **Your app ends access** by withholding the next token: what a session holds lapses at the latest when its last token expires.
- **The key set ends sessions.** A key that leaves the set ends every session it admitted at the next re-check, about 30 s on average, and revokes every ticket it signed.
- **A long-lived client renews.** A publisher that stays connected for longer than its token presents a fresh one on an Auth Stream before it expires. qumo's [funnel](../cli/funnel/) and [HLS egress](../cli/hls/) do so themselves with a signing key; a credential fixed in their `RELAY_URL` grants for its lifetime alone.
- **`reval` is refused.** CAT's `moqt-reval` asks for a live session to be revalidated with a fresh token, which this relay takes on the Auth Stream instead, so a token carrying it is refused like any claim the relay doesn't know.

### Usage reports
With `QUMO_USAGE_URL` set, the relay POSTs a JSON array of records to it every 10 s. Go's [`github.com/qumo-dev/qumo/usage`](https://pkg.go.dev/github.com/qumo-dev/qumo/usage) is the format, `usage.Record`, for a receiver to decode and check (`Record.Validate`):

```json
[{"type": "session_open", "session_id": "…", "kid": "…", "ts": "…"},
 {"type": "usage", "session_id": "…", "kid": "…",
  "metrics": {"gateway.ingress_bytes": 10162, "gateway.egress_bytes": 9223}, "ts": "…"},
 {"type": "session_close", "session_id": "…", "kid": "…",
  "metrics": {"gateway.ingress_bytes": 10438, "gateway.egress_bytes": 9165,
              "gateway.opt_in_seconds.abr": 312}, "reason": "closed", "ts": "…"},
 {"type": "viewers", "run": "…", "kid": "…",
  "metrics": {"gateway.ingress_bytes": 120, "gateway.egress_bytes": 880412}, "ts": "…"}]
```

Byte counts are cumulative and from the relay's point of view (what it received is ingress), so a receiver can take a resent record without counting it twice.

**Sessions that publish a broadcast are reported one by one,** as the first three records: an open, usage every 30 s, and a close. A session publishes when its token has a `publish` pattern, or from when it is granted a ticket that has one: its open comes then, and what it moved as a viewer up to its last 30 s check stays in its key's viewer total, the rest counting as its usage.

**A publishing session's records also carry its opt-in time:** how long it kept broadcasts opted into each egress, `gateway.opt_in_seconds.abr` for [`qumo abr`](../cli/abr/) and `gateway.opt_in_seconds.hls` for [`qumo hls`](../cli/hls/), in whole seconds, added up over its broadcasts (two broadcasts opted into ABR for a minute each are 120). It is the time each announcement of the session beneath `/.abr/` or `/.hls/` lasted on this relay, from when the relay received it until it ended, the session closed or a revoked ticket ended it, so a control plane can bill an opt-in by the time it was used. Only an opt-in the session's grant covers reaches the relay, so an opt-in a key doesn't hold is never counted. An egress the session opted nothing into has no metric. A broadcast opted in through [RTMP or RTSP ingest](../cli/rtmp/#opting-streams-into-hls-and-abr) counts on the ingest's session, under the ingest's own key; the ingest reports the stream itself under its publisher's key ([rtmp → usage](../cli/rtmp/#usage)), so a control plane bills the publisher's key and leaves the ingest's out, as it does any key of its own.

**Every other session is a viewer, and viewers are reported together.** Viewers outnumber publishers by orders of magnitude, and a record per viewer would make the receiver's load grow with the audience. Their bytes are added up per key into one running total since the relay started, sent as a `viewers` record naming the key and the relay's `run`. The `run` is new each time the relay starts, so a restart begins new totals rather than lowering old ones. There is no open or close for viewers, and a total is sent only when it has changed.

Records go out in batches of at most 500. A failed send, a 401, 403, 408, 413 or 429 included, keeps the records and retries them (logged once, then again when it recovers); only a batch the receiver can't read (400 or 422) is dropped. When the relay shuts down, it waits up to 5 s for its last sessions to record their end before the final send.

### What a session may do
- **Refusal:** a WebTransport client gets the HTTP status before the upgrade: 401 for a credential that can't be accepted, 403 for a valid one that may not do what it asks, or 503 while the relay has no usable key set. A native-QUIC session is closed with `0x2` (Unauthorized).
- **Announcements** are routed only if a `publish` pattern of the session's credential or of a ticket in force matches their broadcast; the others are dropped.
- **Subscriptions, track info and fetches** are served only if a `subscribe` pattern matches their broadcast. A refused one is answered `UNAUTHORIZED`.
- **Announce interest** is answered only for a prefix within the root of the session's credential or of a ticket in force ([what a session may list](../cli/auth/#what-a-token-grants)); for another, the announce stream is reset with `UNAUTHORIZED`.
- **When a ticket is revoked or withdrawn,** or replaced by a later ticket for its root ([renewing a grant](../cli/auth/#renewing-a-grant)), what no grant covers any more ends: its subscriptions are cancelled with `UNAUTHORIZED`, and its announce streams outside every root are reset.
- **Expiry** decides only whether a session may start ([above](#credential-expiry-and-live-sessions)): a live session, publisher or subscriber, is not ended by its token's expiry.
- **Why a session ended** is the `reason` of its usage record: `refused` (its key left the set), `closed` (the client or relay closed it normally), `dropped` (the connection was lost) `upgrade_failed` (a WebTransport session that was admitted, whose upgrade then failed, so it never started) or `no_credential` (a session that connected with no token and held no grant for 10 s).
- **Relay peers** and peers this relay dials carry no credential, so nothing above applies to them, and neither does it with auth off.

Metrics: `qumo_relay_auth_requests_total{event,result}` (`admitted`, `refused`, `error`, `busy` for a session that connected with no token while 1024 others held no grant yet, and `unchecked` with auth off), `qumo_relay_tickets_total{result}` (`granted`, `refused`, also for a session holding 33 credentials, `revoked`, `expired`, `superseded` for one a later ticket for its root replaced, `error`, `not_supported`) and `qumo_relay_sessions_ended_total{reason}` (`refused`, and `no_credential` for a session that connected with no token and held no grant for 10 s). `auth_requests_total`'s `event` is `connect`, `revalidate` or `end`; an `end`'s `result` is `ok` or `error`.

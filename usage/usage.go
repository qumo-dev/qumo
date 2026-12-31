// Package usage is the format of the usage reports a qumo relay sends to
// QUMO_USAGE_URL: every 10 s, a POST of a JSON array of Records.
//
// A session that publishes a broadcast is reported by itself: SessionOpen
// when it is admitted, Usage with its cumulative bytes as it runs, and
// SessionClose with its final bytes and why it ended. Every other session is
// a viewer, and viewers are reported together: their bytes, how many they are
// (ViewerSessions), how long they were connected (ViewerSeconds) and how many
// lost their connection (ViewerDrops) are added up per key into one running
// total for the relay's run, sent as Viewers. Viewers
// outnumber publishers by orders of magnitude, so a record per viewer would
// make a receiver's load grow with the audience.
//
// An RTMP or RTSP ingest sends the same records for each stream pushed to
// it, under the key of the publisher's token: SessionOpen, Usage and
// SessionClose with the media it took in (IngestMediaBytes).
//
// The HLS and ABR egresses report what they deliver, the same way, one
// session per broadcast they serve: how long they packaged it as HLS
// (HLSPackageSeconds) or transcoded it into renditions (ABRTranscodeSeconds),
// under the key that holds the broadcast's opt-in. Those records name the
// Broadcast, and every record names the Run of the server that sent it, so a
// receiver can tell two egresses serving one broadcast apart.
//
// Every metric is cumulative, and byte counts are from the relay's point of view (what it
// received is ingress), so a receiver can take a resent record without
// counting it twice. A relay that restarts begins a new Run, whose viewer
// totals start again from zero rather than lowering the old ones.
package usage

import (
	"errors"
	"fmt"
	"time"
)

// Type is what a record reports.
type Type string

// The record types.
const (
	// SessionOpen is a publishing session admitted.
	SessionOpen Type = "session_open"
	// Usage is a publishing session's cumulative bytes so far.
	Usage Type = "usage"
	// SessionClose is a publishing session's end, with its final bytes and
	// its Reason.
	SessionClose Type = "session_close"
	// Viewers is the cumulative bytes, sessions, seconds and drops of every
	// viewer session of one key in one Run of the relay.
	Viewers Type = "viewers"
)

// The metrics a record carries, in bytes.
const (
	// IngressBytes is what the relay received.
	IngressBytes = "gateway.ingress_bytes"
	// EgressBytes is what the relay sent.
	EgressBytes = "gateway.egress_bytes"
)

// The metrics only a Viewers record carries, about the relay's own viewer
// sessions. They count sessions, not people: someone who reconnects, or
// watches in two tabs, is two. A viewer that watches through an HLS egress or
// a CDN has no session with the relay and is in none of them.
const (
	// ViewerSessions is how many viewer sessions began: admitted by the
	// relay, also one whose WebTransport upgrade then failed.
	ViewerSessions = "gateway.viewer_sessions"
	// ViewerSeconds is how long viewer sessions were connected, added up, in
	// whole seconds. Over an interval, its growth divided by the interval's
	// length is the average number of viewers connected at once. A session
	// whose end the relay never saw counts up to when it last checked it.
	ViewerSeconds = "gateway.viewer_seconds"
	// ViewerDrops is how many viewer sessions ended because their connection
	// was lost (ReasonDropped).
	ViewerDrops = "gateway.viewer_drops"
)

// IngestMediaBytes is the media an RTMP or RTSP ingest took in from a
// publisher: the payload of every frame, without the protocol around it.
const IngestMediaBytes = "ingest.media_bytes"

// The seconds an egress served a broadcast for, whole seconds, cumulative.
const (
	// HLSPackageSeconds is how long qumo hls packaged a broadcast as HLS.
	HLSPackageSeconds = "hls.package_seconds"
	// ABRTranscodeSeconds is how long qumo abr transcoded a broadcast into
	// renditions.
	ABRTranscodeSeconds = "abr.transcode_seconds"
)

// Why a publishing session ended, the Reason of its SessionClose.
const (
	// ReasonRefused is a session the relay ended because a re-check refused
	// its credential, as when its key left the key set.
	ReasonRefused = "refused"
	// ReasonClosed is a session the client or the relay closed normally.
	ReasonClosed = "closed"
	// ReasonDropped is a session whose connection was lost.
	ReasonDropped = "dropped"
	// ReasonUpgradeFailed is a WebTransport session that was admitted but
	// whose upgrade then failed, so it never started.
	ReasonUpgradeFailed = "upgrade_failed"
	// ReasonUnauthenticated is a session that connected with no credential and
	// that the relay closed because it held no grant for its deadline.
	ReasonUnauthenticated = "no_credential"
)

// Record is one record of a report.
type Record struct {
	Type Type `json:"type"`
	// SessionID names the publishing session of a SessionOpen, Usage or
	// SessionClose.
	SessionID string `json:"session_id,omitempty"`
	// Run names the run of the server that sent the record: a Viewers total
	// belongs to it, and a session was served by it.
	Run string `json:"run,omitempty"`
	// Broadcast names the broadcast an egress's session served (HLS, ABR).
	Broadcast string `json:"broadcast,omitempty"`
	// KID is the key that signed the sessions' credentials.
	KID string `json:"kid"`
	// Metrics are cumulative counts by metric name, on every record but a
	// SessionOpen.
	Metrics map[string]int64 `json:"metrics,omitempty"`
	// Reason is why a SessionClose's session ended.
	Reason string `json:"reason,omitempty"`
	// TS is when the relay wrote the record, to the second.
	TS time.Time `json:"ts"`
}

// Validate reports whether r has the fields its type needs: a KID and a TS;
// a SessionID on a session record, whose Broadcast, an egress's, comes with a
// Run; a Run on Viewers, with neither a SessionID nor a Broadcast; and
// Metrics, none negative, on every record but a SessionOpen.
func (r Record) Validate() error {
	switch r.Type {
	case SessionOpen, Usage, SessionClose:
		if r.SessionID == "" {
			return fmt.Errorf("usage: a %s record needs a session_id", r.Type)
		}
		if r.Broadcast != "" && r.Run == "" {
			return fmt.Errorf("usage: a %s record with a broadcast needs a run", r.Type)
		}
	case Viewers:
		if r.Run == "" {
			return errors.New("usage: a viewers record needs a run")
		}
		if r.SessionID != "" {
			return errors.New("usage: a viewers record has no session_id")
		}
		if r.Broadcast != "" {
			return errors.New("usage: a viewers record has no broadcast")
		}
	default:
		return fmt.Errorf("usage: unknown record type %q", r.Type)
	}
	if r.KID == "" {
		return fmt.Errorf("usage: a %s record needs a kid", r.Type)
	}
	if r.TS.IsZero() {
		return fmt.Errorf("usage: a %s record needs a ts", r.Type)
	}
	if r.Type != SessionOpen && len(r.Metrics) == 0 {
		return fmt.Errorf("usage: a %s record needs metrics", r.Type)
	}
	for name, v := range r.Metrics {
		if v < 0 {
			return fmt.Errorf("usage: metric %s is negative", name)
		}
	}
	return nil
}

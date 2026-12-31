package relay

import (
	"context"
	"math"
	"sync"
	"time"

	"github.com/qumo-dev/qumo/internal/auth"
	"github.com/qumo-dev/qumo/internal/meter"
	"github.com/qumo-dev/qumo/usage"
)

const (
	// sessionGrace is how long a session is remembered after it was last
	// heard of, at connect or a revalidate, for an end that arrives late.
	sessionGrace = 5 * time.Minute
	// forgetInterval is how often sessions whose end never came are looked
	// for.
	forgetInterval = 10 * time.Second
)

// usageSession is what the reporter remembers of a verified session.
type usageSession struct {
	kid string
	// publishes is a session that may publish a broadcast, reported by
	// itself; every other session is a viewer, in its key's viewer total.
	publishes bool
	// seen is when the session was last heard of, at connect or a
	// revalidate: one whose end never came is forgotten once it stops being
	// revalidated.
	seen time.Time
	// counted is how much of a viewer session's bytes its key's viewer total
	// already holds. A viewer that became a publisher keeps it, and its
	// usage records carry only what it moved beyond it.
	counted auth.Bytes
	// timed is up to when a viewer session's time is in its key's viewer
	// total.
	timed time.Time
}

// viewerTotal is what the viewer sessions of one key add up to in this run
// of the relay. Nothing in it ever goes down.
type viewerTotal struct {
	bytes    auth.Bytes
	sessions int64
	drops    int64
	// seconds and rest are how long the sessions were connected. They are not
	// one time.Duration, which holds 292 years: a day of 100,000 viewers.
	seconds int64
	rest    time.Duration // less than a second
}

// connected adds d to how long the sessions were connected.
func (t *viewerTotal) connected(d time.Duration) {
	t.rest += d
	t.seconds += int64(t.rest / time.Second)
	t.rest %= time.Second
}

func (t *viewerTotal) metrics() map[string]int64 {
	m := usageMetrics(t.bytes)
	m[usage.ViewerSessions] = t.sessions
	m[usage.ViewerSeconds] = t.seconds
	m[usage.ViewerDrops] = t.drops
	return m
}

// usageReporter reports the relay's sessions through a meter.Reporter.
// A nil usageReporter ignores every call.
//
// A session that may publish is reported by itself: an open when it is
// admitted, its cumulative bytes at each revalidate, and a close with the
// final totals. Every other session is a viewer, added up per key into one
// running total for this run of the relay (viewerTotal), sent as a viewers
// record. No open or close is sent for viewers.
type usageReporter struct {
	meter *meter.Reporter
	now   func() time.Time

	mu       sync.Mutex
	sessions map[string]usageSession
	viewers  map[string]*viewerTotal // by kid
	// closed is when each session that ended was closed, until it is
	// forgotten as a stale one would be: an open that comes after its
	// close, from a ticket granted as the session ended, is ignored.
	closed map[string]time.Time
}

func newUsageReporter(m *meter.Reporter) *usageReporter {
	return &usageReporter{
		meter:    m,
		now:      time.Now,
		sessions: map[string]usageSession{},
		viewers:  map[string]*viewerTotal{},
		closed:   map[string]time.Time{},
	}
}

// open records a session admitted at connect, or bound to a key by the first
// ticket granted on it. One that was closed already is not brought back.
func (r *usageReporter) open(id string, s usageSession) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ended := r.closed[id]; ended {
		return
	}
	s.seen = r.now()
	s.timed = s.seen
	r.sessions[id] = s
	if s.publishes {
		r.meter.Open(id, s.kid)
		return
	}
	t := r.viewerTotal(s.kid)
	t.sessions++
	r.meter.Total(s.kid, t.metrics())
}

// publishing records that a viewer session may now publish, such as by a
// ticket it presented: it is reported by itself from now on, opening with a
// session_open. What it moved as a viewer up to its last revalidate stays in
// its key's viewer total; what it moved since is reported as its usage. Its
// time as a viewer ends now. A session it doesn't know, or that publishes already, is left as it is.
func (r *usageReporter) publishing(id string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	s, ok := r.sessions[id]
	if !ok || s.publishes {
		return
	}
	t := r.viewerTotal(s.kid)
	s = r.countTime(t, s)
	r.meter.Total(s.kid, t.metrics())
	s.publishes = true
	r.sessions[id] = s
	r.meter.Open(id, s.kid)
}

// revalidated records a session's cumulative bytes at a revalidate and, when
// live is set, that the session is still live. A session it doesn't know is
// left unknown.
func (r *usageReporter) revalidated(id string, b auth.Bytes, live bool) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	s, ok := r.sessions[id]
	if !ok {
		return
	}
	if live {
		s.seen = r.now()
	}
	switch {
	case !s.publishes:
		t := r.viewerTotal(s.kid)
		s = r.countTime(t, countBytes(t, s, b))
		r.meter.Total(s.kid, t.metrics())
	case b.Sent > s.counted.Sent || b.Received > s.counted.Received:
		r.meter.Report(id, usageMetrics(bytesSince(b, s.counted)))
	}
	r.sessions[id] = s
}

// close records a session's end with its final totals and forgets it. It
// reports false for a session it doesn't know.
func (r *usageReporter) close(id string, b auth.Bytes, reason string) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed[id] = r.now()
	s, ok := r.sessions[id]
	if !ok {
		return false
	}
	delete(r.sessions, id)
	if !s.publishes {
		t := r.viewerTotal(s.kid)
		r.countTime(t, countBytes(t, s, b))
		if reason == endDropped {
			t.drops++
		}
		r.meter.Total(s.kid, t.metrics())
		return true
	}
	r.meter.Close(id, usageMetrics(bytesSince(b, s.counted)), reason)
	return true
}

// viewerTotal returns the viewer total of key kid. The caller holds mu.
func (r *usageReporter) viewerTotal(kid string) *viewerTotal {
	t := r.viewers[kid]
	if t == nil {
		t = &viewerTotal{}
		r.viewers[kid] = t
	}
	return t
}

// countTime adds to t how long viewer session s was connected since that was
// last counted, and returns s with that recorded. The caller holds mu.
func (r *usageReporter) countTime(t *viewerTotal, s usageSession) usageSession {
	now := r.now()
	if d := now.Sub(s.timed); d > 0 {
		t.connected(d)
		s.timed = now
	}
	return s
}

// countBytes adds to t what viewer session s moved since that was last
// counted, and returns s with that recorded.
func countBytes(t *viewerTotal, s usageSession, b auth.Bytes) usageSession {
	if b.Sent > s.counted.Sent {
		t.bytes.Sent += b.Sent - s.counted.Sent
		s.counted.Sent = b.Sent
	}
	if b.Received > s.counted.Received {
		t.bytes.Received += b.Received - s.counted.Received
		s.counted.Received = b.Received
	}
	return s
}

func usageMetrics(b auth.Bytes) map[string]int64 {
	return map[string]int64{usage.IngressBytes: clampInt64(b.Received), usage.EgressBytes: clampInt64(b.Sent)}
}

func clampInt64(v uint64) int64 {
	if v > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(v)
}

// runForget forgets sessions whose end never came until ctx ends.
func (r *usageReporter) runForget(ctx context.Context) {
	ticker := time.NewTicker(forgetInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			r.forgetStale()
		}
	}
}

// forgetStale drops sessions whose end never came: those not heard of for
// sessionGrace.
func (r *usageReporter) forgetStale() {
	r.mu.Lock()
	defer r.mu.Unlock()
	cutoff := r.now().Add(-sessionGrace)
	for id, s := range r.sessions {
		if s.seen.Before(cutoff) {
			delete(r.sessions, id)
			r.meter.Forget(id)
		}
	}
	for id, at := range r.closed {
		if at.Before(cutoff) {
			delete(r.closed, id)
		}
	}
}

// bytesSince returns what b moved beyond base, each total at least zero.
func bytesSince(b, base auth.Bytes) auth.Bytes {
	return auth.Bytes{Sent: b.Sent - min(b.Sent, base.Sent), Received: b.Received - min(b.Received, base.Received)}
}

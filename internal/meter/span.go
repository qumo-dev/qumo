package meter

import (
	"crypto/rand"
	"sync"
	"time"

	"github.com/qumo-dev/qumo/usage"
)

// SpanInterval is how often a Span reports the seconds served so far.
const SpanInterval = 30 * time.Second

// A Span reports how long an egress serves one broadcast, as a session of its
// own: an open when it starts, the whole seconds served so far every
// SpanInterval under its metric, and a close with the final seconds. Only
// the time between Resume and Pause counts, so a broadcast an egress keeps
// trying to reach is not billed while it can't. Its methods are safe for
// concurrent use, and a nil Span does nothing.
type Span struct {
	r      *Reporter
	id     string
	metric string
	stop   chan struct{}
	done   chan struct{}

	mu      sync.Mutex
	served  time.Duration // time served before since
	since   time.Time     // when serving resumed, while serving
	serving bool
	ended   bool
}

// StartSpan opens a span of broadcast served under key kid, reported as
// metric. It returns nil, a span that does nothing, for a nil Reporter or no
// key. End it when the egress stops serving the broadcast.
func (r *Reporter) StartSpan(kid, broadcast, metric string) *Span {
	if r == nil || kid == "" {
		return nil
	}
	s := &Span{
		r: r, id: rand.Text(), metric: metric,
		stop: make(chan struct{}), done: make(chan struct{}),
	}
	r.OpenBroadcast(s.id, kid, broadcast)
	go s.run()
	return s
}

// run reports the seconds served every SpanInterval until End.
func (s *Span) run() {
	defer close(s.done)
	ticker := time.NewTicker(SpanInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.stop:
			return
		case <-ticker.C:
			s.r.Report(s.id, s.metrics())
		}
	}
}

// Resume starts counting: the egress serves the broadcast from now.
func (s *Span) Resume() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.serving && !s.ended {
		s.since, s.serving = time.Now(), true
	}
}

// Pause stops counting: the egress no longer serves the broadcast.
func (s *Span) Pause() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pauseLocked()
}

func (s *Span) pauseLocked() {
	if s.serving {
		s.served += time.Since(s.since)
		s.serving = false
	}
}

// End stops counting and closes the span with the seconds served. Later
// calls do nothing.
func (s *Span) End() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.ended {
		s.mu.Unlock()
		return
	}
	s.pauseLocked()
	s.ended = true
	s.mu.Unlock()
	close(s.stop)
	<-s.done
	s.r.Close(s.id, s.metrics(), usage.ReasonClosed)
}

// metrics is the span's whole seconds served so far, under its metric.
func (s *Span) metrics() map[string]int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	served := s.served
	if s.serving {
		served += time.Since(s.since)
	}
	return map[string]int64{s.metric: int64(served / time.Second)}
}

package meter

import (
	"crypto/rand"
	"log/slog"
	"sync"
	"time"

	"github.com/qumo-dev/qumo/usage"
)

// SpanInterval is how often a Span reports the seconds served so far.
const SpanInterval = 30 * time.Second

// A Span reports how long an egress serves one broadcast, as a session of its
// own: an open, the whole seconds served so far every SpanInterval under its
// metric, and a close with the final seconds. Only the time between Resume
// and Pause counts, so a broadcast an egress keeps trying to reach is not
// billed while it can't.
//
// The key it is reported under is looked up until found: the session opens
// then, carrying every second served since the span began, so a key set that
// loads, or learns the key, after the broadcast arrived loses nothing. Its
// methods are safe for concurrent use, and a nil Span does nothing.
type Span struct {
	r         *Reporter
	id        string
	broadcast string
	metric    string
	key       func() (string, bool)
	stop      chan struct{}
	done      chan struct{}

	mu      sync.Mutex
	open    bool          // the session is open: its key was found
	served  time.Duration // time served before since
	since   time.Time     // when serving resumed, while serving
	serving bool
	ended   bool
}

// StartSpan begins a span of broadcast, reported as metric under the key key
// names, once it names one. It returns nil, a span that does nothing, for a
// nil Reporter. End it when the egress stops serving the broadcast.
func (r *Reporter) StartSpan(broadcast, metric string, key func() (kid string, ok bool)) *Span {
	if r == nil {
		return nil
	}
	s := &Span{
		r: r, id: rand.Text(), broadcast: broadcast, metric: metric, key: key,
		stop: make(chan struct{}), done: make(chan struct{}),
	}
	s.mu.Lock()
	s.openLocked()
	s.mu.Unlock()
	go s.run()
	return s
}

// openLocked opens the session once key names its key, and reports whether
// it is open. The caller holds mu.
func (s *Span) openLocked() bool {
	if !s.open {
		if kid, ok := s.key(); ok {
			s.r.OpenBroadcast(s.id, kid, s.broadcast)
			s.open = true
		}
	}
	return s.open
}

// run reports the seconds served every SpanInterval until End, looking the
// key up again while it is unknown.
func (s *Span) run() {
	defer close(s.done)
	ticker := time.NewTicker(SpanInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.stop:
			return
		case <-ticker.C:
			s.mu.Lock()
			if s.openLocked() {
				s.r.Report(s.id, s.metricsLocked())
			}
			s.mu.Unlock()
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

// End stops counting and closes the span with the seconds served, looking
// its key up a last time. A span whose key was never found is logged and
// reports nothing. Later calls do nothing.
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

	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.openLocked() {
		slog.Warn(s.r.name+": no key in the key set holds the broadcast's opt-in; its usage is not reported",
			"broadcast", s.broadcast, "metric", s.metric, "seconds", int64(s.served/time.Second))
		return
	}
	s.r.Close(s.id, s.metricsLocked(), usage.ReasonClosed)
}

// metricsLocked is the span's whole seconds served so far, under its
// metric. The caller holds mu.
func (s *Span) metricsLocked() map[string]int64 {
	served := s.served
	if s.serving {
		served += time.Since(s.since)
	}
	return map[string]int64{s.metric: int64(served / time.Second)}
}

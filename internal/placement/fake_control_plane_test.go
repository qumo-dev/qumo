package placement

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"sync"
	"time"
)

// low-level utility: http.RoundTripper is the seam between the heartbeat
// and the network, faked so that a synctest bubble runs it on fake time.

// fakeControlPlane answers heartbeats in memory and records those it
// answers. statuses is the answers in order, the last repeating; empty
// answers 204. delay is how long each answer takes.
type fakeControlPlane struct {
	mu       sync.Mutex
	statuses []int
	delay    time.Duration
	reports  []fakeReport
}

// fakeReport is a heartbeat the fake received: when it arrived and was
// answered, what it said and how it was answered.
type fakeReport struct {
	sent, answered time.Time
	status         string
	full           bool
	answer         int
}

var _ http.RoundTripper = (*fakeControlPlane)(nil)

func (f *fakeControlPlane) RoundTrip(req *http.Request) (*http.Response, error) {
	sent := time.Now()
	data, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	var hb body
	if err := json.Unmarshal(data, &hb); err != nil {
		return nil, err
	}
	f.mu.Lock()
	delay := f.delay
	f.mu.Unlock()
	if delay > 0 {
		// As a real transport, it gives up when the request's context ends.
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-req.Context().Done():
			return nil, req.Context().Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	answer := http.StatusNoContent
	if len(f.statuses) > 0 {
		answer = f.statuses[0]
		if len(f.statuses) > 1 {
			f.statuses = f.statuses[1:]
		}
	}
	f.reports = append(f.reports, fakeReport{sent: sent, answered: time.Now(), status: hb.Status, full: hb.Full, answer: answer})
	return &http.Response{
		StatusCode: answer,
		Body:       io.NopCloser(bytes.NewReader(nil)),
		Header:     http.Header{},
		Request:    req,
	}, nil
}

// answer sets the answers from now on.
func (f *fakeControlPlane) answer(statuses ...int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.statuses = statuses
}

// received is the heartbeats received so far.
func (f *fakeControlPlane) received() []fakeReport {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeReport(nil), f.reports...)
}

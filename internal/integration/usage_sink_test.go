//go:build integration

package integration

import (
	"encoding/json"
	"net/http"
	"sync"

	"github.com/qumo-dev/qumo/usage"
)

// usageSink records the usage records POSTed to it.
type usageSink struct {
	mu      sync.Mutex
	records []usage.Record
}

func (s *usageSink) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var batch []usage.Record
	if err := json.NewDecoder(r.Body).Decode(&batch); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records = append(s.records, batch...)
}

func (s *usageSink) all() []usage.Record {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]usage.Record(nil), s.records...)
}

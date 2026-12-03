package abr

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/qumo-dev/qumo/internal/meter"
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

// A transcoded broadcast is reported under the key that holds its opt-in,
// naming the broadcast; one no key holds, or a transcoder without a meter,
// reports nothing.
func TestTranscoder_Span(t *testing.T) {
	tests := map[string]struct {
		keys      optInKeys
		noMeter   bool
		wantTypes []usage.Type
	}{
		"the key that holds the opt-in": {keys: fakeOptInKeys{kid: "k1"}, wantTypes: []usage.Type{usage.SessionOpen, usage.SessionClose}},
		"no key holds it":               {keys: fakeOptInKeys{}},
		"no key set":                    {},
		"no meter":                      {keys: fakeOptInKeys{kid: "k1"}, noMeter: true},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			sink := &usageSink{}
			srv := httptest.NewServer(sink)
			defer srv.Close()
			m, err := meter.New(meter.Config{Name: "abr", URL: srv.URL})
			require.NoError(t, err)
			tc := &Transcoder{Meter: m, Keys: tt.keys}
			if tt.noMeter {
				tc.Meter = nil
			}

			span := tc.span("/acme/live/cam")
			span.Resume()
			span.End()
			require.NoError(t, m.Flush(t.Context()))

			var types []usage.Type
			for _, rec := range sink.all() {
				types = append(types, rec.Type)
				assert.Equal(t, "k1", rec.KID)
				assert.Equal(t, "/acme/live/cam", rec.Broadcast)
				assert.NoError(t, rec.Validate())
			}
			assert.Equal(t, tt.wantTypes, types)
			if len(types) == 2 {
				assert.Contains(t, sink.all()[1].Metrics, usage.ABRTranscodeSeconds)
			}
		})
	}
}

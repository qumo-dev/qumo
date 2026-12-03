package hls

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/okdaichi/qumo-ledger/ledger/store/mem"
	"github.com/qumo-dev/gomoqt/moqt"
	"github.com/qumo-dev/gomoqt/msf"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/qumo-dev/qumo/internal/meter"
	"github.com/qumo-dev/qumo/internal/optin"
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

// A packaged broadcast is reported under the key that holds its opt-in,
// naming the broadcast; one no key holds, or an egress without a meter,
// reports nothing.
func TestFeedConfig_Span(t *testing.T) {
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
			m, err := meter.New(meter.Config{Name: "hls", URL: srv.URL})
			require.NoError(t, err)
			cfg := feedConfig{meter: m, keys: tt.keys}
			if tt.noMeter {
				cfg.meter = nil
			}

			span := cfg.span("/acme/live/cam")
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
				assert.Contains(t, sink.all()[1].Metrics, usage.HLSPackageSeconds)
			}
		})
	}
}

// A broadcast opted into HLS is reported from when its tracks are packaged
// until its opt-in ends: an open, then a close with the seconds, naming the
// broadcast, under the key that holds the opt-in.
func TestHandleAnnouncement_ReportsPackaging(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	width, height := int64(640), int64(360)
	catalog := msf.Catalog{Version: msf.CurrentVersion, Tracks: []msf.Track{{
		Name: "video", Role: msf.RoleVideo, Packaging: msf.PackagingLOC, IsLive: new(true),
		Codec: "vp09.00.10.08", Width: &width, Height: &height,
		Bitrate: new(int64(1_000_000)), Framerate: new(int64(30)),
	}}}
	pubMux := moqt.NewTrackMux(0)
	pubMux.PublishFunc(ctx, "/live/cam", serveCatalog(t, catalog))
	pubMux.Publish(ctx, "/.hls/live/cam", optin.Handler("/live/cam"))
	sess := loopbackPublisher(t, ctx, pubMux)

	sink := &usageSink{}
	srv := httptest.NewServer(sink)
	defer srv.Close()
	m, err := meter.New(meter.Config{Name: "hls", URL: srv.URL})
	require.NoError(t, err)
	cfg := feedConfig{liveTimeout: time.Second, meter: m, keys: fakeOptInKeys{kid: "k1"}}

	annCtx, endAnn := context.WithCancel(ctx)
	ann, _ := moqt.NewAnnouncement(annCtx, "/.hls/live/cam")
	done := make(chan struct{})
	go func() {
		defer close(done)
		handleAnnouncement(ctx, sess, ann, mem.New(), newStreamMux(time.Second, viewerAccess{}), newBroadcastGate(), 4, cfg)
	}()
	require.Eventually(t, func() bool {
		require.NoError(t, m.Flush(ctx))
		return len(sink.all()) > 0
	}, 10*time.Second, 50*time.Millisecond, "no session_open once the broadcast is packaged")
	time.Sleep(1100 * time.Millisecond)
	endAnn()
	<-done
	require.NoError(t, m.Flush(ctx))

	records := sink.all()
	require.Len(t, records, 2)
	assert.Equal(t, usage.SessionOpen, records[0].Type)
	assert.Equal(t, usage.SessionClose, records[1].Type)
	assert.GreaterOrEqual(t, records[1].Metrics[usage.HLSPackageSeconds], int64(1))
	for _, rec := range records {
		assert.Equal(t, "k1", rec.KID)
		assert.Equal(t, "/live/cam", rec.Broadcast)
	}
}

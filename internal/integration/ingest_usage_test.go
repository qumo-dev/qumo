//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/qumo-dev/gomoqt/moqt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/qumo-dev/qumo/internal/ffpub"
	"github.com/qumo-dev/qumo/internal/ingest"
	"github.com/qumo-dev/qumo/internal/meter"
	"github.com/qumo-dev/qumo/token"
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

// TestIngest_ReportsUsage pushes a stream over RTMP to an ingest that checks
// its token against a key set and reports usage. The stream's close record is
// under the tenant's key and carries the media the ingest took in, so a
// control plane bills a stream pushed over RTMP as it bills one published
// over MoQ.
func TestIngest_ReportsUsage(t *testing.T) {
	if !ffpub.Available() {
		t.Skip("ffmpeg not on PATH")
	}
	tenant, err := token.GenerateKey("/live/")
	require.NoError(t, err)
	verifier := verifierFor(t, tenant.Public())
	sign := func(g token.Grant) string {
		tok, err := token.Sign(tenant, g, time.Minute)
		require.NoError(t, err)
		return tok
	}
	sink := &usageSink{}
	usageSrv := httptest.NewServer(sink)
	t.Cleanup(usageSrv.Close)
	m, err := meter.New(meter.Config{Name: "rtmp", URL: usageSrv.URL})
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	mux := moqt.NewTrackMux(0)
	srv := ingest.NewRTMPServer(ingest.RTMPConfig{
		Addr: "127.0.0.1:0", TrackMux: mux, Authorize: verifyingAuthorizer(verifier), Meter: m,
	})
	errCh := make(chan error, 1)
	go func() { errCh <- srv.ListenAndServe(ctx) }()
	t.Cleanup(func() {
		cancel()
		_ = srv.Shutdown(context.Background())
		<-errCh
	})
	var rtmpAddr string
	require.Eventually(t, func() bool {
		if a := srv.Addr(); a != nil {
			rtmpAddr = a.String()
			return true
		}
		return false
	}, 5*time.Second, 10*time.Millisecond, "RTMP server never started listening")

	streamKey := "metered?jwt=" + sign(token.Grant{Root: "/live/", Publish: []string{"/metered"}})
	pub := ffpub.New(ffpub.Config{
		URL: fmt.Sprintf("rtmp://%s/live/%s", rtmpAddr, streamKey),
		GOP: 30, Width: 320, Height: 240, Framerate: 30,
	})
	pubCtx, stopPub := context.WithCancel(ctx)
	require.NoError(t, pub.Start(pubCtx))
	require.Eventually(t, func() bool {
		ann, _ := mux.TrackHandler("/live/metered")
		return ann != nil
	}, 10*time.Second, 50*time.Millisecond, "the ingest did not publish the stream")

	// Let some media in, then the publisher stops.
	time.Sleep(time.Second)
	stopPub()
	_ = pub.Wait()
	var closed *usage.Record
	require.Eventually(t, func() bool {
		if m.Flush(ctx) != nil {
			return false
		}
		for _, rec := range sink.all() {
			if rec.Type == usage.SessionClose {
				closed = &rec
			}
		}
		return closed != nil
	}, 10*time.Second, 100*time.Millisecond, "no session_close for the stream")

	assert.Equal(t, tenant.ID, closed.KID, "the tenant's key, from its token")
	assert.Positive(t, closed.Metrics[usage.IngestMediaBytes], "the media the ingest took in")
	assert.NoError(t, closed.Validate())
}

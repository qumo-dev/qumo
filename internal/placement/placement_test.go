package placement

import (
	"io"
	"math"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/qumo-dev/qumo/internal/reqsign/reqsigntest"
)

// testRelayURL is a relay's own URL in a control plane's registry.
const testRelayURL = "https://cp.example.com/v1/relays/qumo-relay-tk1a-1"

// testReporter is a Reporter to cp, in memory.
func testReporter(tb testing.TB, cp *fakeControlPlane) *Reporter {
	tb.Helper()
	r, err := New(Config{URL: testRelayURL, Region: "tk1a", Host: "tk1a-1.relay.example.com", Port: 4433, Role: RoleHub})
	require.NoError(tb, err)
	r.client = &http.Client{Transport: cp}
	return r
}

func ptr(v int64) *int64 { return &v }

// statuses is what the reports said, in order.
func statuses(reports []fakeReport) []string {
	var out []string
	for _, r := range reports {
		out = append(out, r.status)
	}
	return out
}

// A heartbeat is the body the control plane reads, PUT to the relay's own
// URL, signed with its peer identity as a heartbeat and carrying the token
// when one is set. A figure the relay doesn't know is left out, not sent as
// 0.
func TestReporter_Put(t *testing.T) {
	type received struct {
		method, path, contentType, authorization string
		body                                     []byte
		relay                                    string
		err                                      error
	}
	seen := make(chan received, 1)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		got := received{method: r.Method, path: r.URL.Path, contentType: r.Header.Get("Content-Type"),
			authorization: r.Header.Get("Authorization"), body: data, err: err}
		if err == nil {
			_, got.relay, got.err = reqsigntest.VerifyHeartbeat(r, data)
		}
		seen <- got
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	r, err := New(Config{
		URL:    srv.URL + "/v1/relays/qumo-relay-tk1a-1",
		Token:  "relay-token",
		Signer: reqsigntest.Signer(t),
		Region: "tk1a",
		Host:   " tk1a-1.relay.example.com ",
		Port:   4433,
		Role:   RoleHub,
	})
	require.NoError(t, err)
	r.client = srv.Client()
	load := Load{
		Full:            true,
		Sessions:        ptr(12),
		EgressKbps:      ptr(75000),
		MaxEgressKbps:   ptr(80000),
		SessionsRefused: ptr(3),
		RTTP95Ms:        ptr(0),
	}

	require.NoError(t, r.put(t.Context(), statusServing, load))

	got := <-seen
	require.NoError(t, got.err)
	assert.Equal(t, http.MethodPut, got.method)
	assert.Equal(t, "/v1/relays/qumo-relay-tk1a-1", got.path)
	assert.Equal(t, "application/json", got.contentType)
	assert.Equal(t, "Bearer relay-token", got.authorization)
	assert.Equal(t, "qumo-relay-tk1a-1", got.relay, "the control plane takes it for the relay of its certificate")
	assert.JSONEq(t, `{
		"region": "tk1a", "host": "tk1a-1.relay.example.com", "port": 4433, "role": "hub",
		"status": "serving", "full": true, "sessions": 12, "egress_kbps": 75000,
		"max_egress_kbps": 80000, "sessions_refused": 3, "rtt_p95_ms": 0
	}`, string(got.body))
}

// A heartbeat the control plane did not take is an error that says why.
func TestReporter_Put_Refused(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, err := io.WriteString(w, "{\"error\":\"a relay may report only itself\",\n\"code\":\"relay_not_self\"}")
		assert.NoError(t, err)
	}))
	defer srv.Close()
	r, err := New(Config{URL: srv.URL + "/v1/relays/qumo-relay-tk1a-1", Port: 4433, Role: RoleHub})
	require.NoError(t, err)
	r.client = srv.Client()

	err = r.put(t.Context(), statusServing, Load{})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "403")
	assert.Contains(t, err.Error(), "relay_not_self")
	assert.NotContains(t, err.Error(), "\n", "a log line stays one line")
}

func TestNew(t *testing.T) {
	tests := map[string]struct {
		cfg     Config
		wantErr bool
	}{
		"a hub":                     {cfg: Config{URL: testRelayURL, Port: 4433, Role: RoleHub}},
		"an edge":                   {cfg: Config{URL: testRelayURL, Port: 4433, Role: RoleEdge}},
		"http to a loopback host":   {cfg: Config{URL: "http://127.0.0.1:8181/v1/relays/r", Port: 4433, Role: RoleHub}},
		"http to localhost":         {cfg: Config{URL: "http://localhost:8181/v1/relays/r", Port: 4433, Role: RoleHub}},
		"the lowest port":           {cfg: Config{URL: testRelayURL, Port: 1, Role: RoleHub}},
		"the highest port":          {cfg: Config{URL: testRelayURL, Port: 65535, Role: RoleHub}},
		"plain http off loopback":   {cfg: Config{URL: "http://cp.example.com/v1/relays/r", Port: 4433, Role: RoleHub}, wantErr: true},
		"another scheme":            {cfg: Config{URL: "ftp://cp.example.com/v1/relays/r", Port: 4433, Role: RoleHub}, wantErr: true},
		"a URL that does not parse": {cfg: Config{URL: "https://cp.example.com/%zz", Port: 4433, Role: RoleHub}, wantErr: true},
		"no role":                   {cfg: Config{URL: testRelayURL, Port: 4433}, wantErr: true},
		"another role":              {cfg: Config{URL: testRelayURL, Port: 4433, Role: "origin"}, wantErr: true},
		"a role in another case":    {cfg: Config{URL: testRelayURL, Port: 4433, Role: "Hub"}, wantErr: true},
		"port 0":                    {cfg: Config{URL: testRelayURL, Port: 0, Role: RoleHub}, wantErr: true},
		"a port out of range":       {cfg: Config{URL: testRelayURL, Port: 65536, Role: RoleHub}, wantErr: true},
		"a negative port":           {cfg: Config{URL: testRelayURL, Port: -1, Role: RoleHub}, wantErr: true},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			r, err := New(tt.cfg)

			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.cfg.URL, r.URL())
		})
	}
}

// While nothing changes, the relay reports every 15 s (at the first check
// past it), the first a check after it starts.
func TestReporter_Run_Periodic(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cp := &fakeControlPlane{}
		start := time.Now()
		stop := testReporter(t, cp).Start((&fakeLoadSource{}).read)

		time.Sleep(40 * time.Second)
		synctest.Wait() // the reporter has done what is due by now
		reports := cp.received()
		stop()

		require.Len(t, reports, 3)
		var at []time.Duration
		for _, r := range reports {
			assert.Equal(t, statusServing, r.status)
			at = append(at, r.sent.Sub(start))
		}
		assert.Equal(t, []time.Duration{2 * time.Second, 18 * time.Second, 34 * time.Second}, at)
	})
}

// A change of fullness is reported at the next check, not at the next 15 s.
func TestReporter_Run_FullChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cp := &fakeControlPlane{}
		src := &fakeLoadSource{}
		start := time.Now()
		stop := testReporter(t, cp).Start(src.read)

		time.Sleep(5 * time.Second)
		src.setFull(true)
		time.Sleep(2 * time.Second)
		synctest.Wait()
		reports := cp.received()
		stop()

		require.Len(t, reports, 2)
		assert.False(t, reports[0].full)
		assert.True(t, reports[1].full)
		assert.Equal(t, 6*time.Second, reports[1].sent.Sub(start))
	})
}

// A report the control plane did not take is retried after a backoff that
// doubles from 2 s to at most 15 s, with jitter between half the wait and
// all of it (sent at the first check past it); once one is taken, the next
// waits the 15 s again.
func TestReporter_Run_Backoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cp := &fakeControlPlane{statuses: []int{http.StatusServiceUnavailable}}
		stop := testReporter(t, cp).Start((&fakeLoadSource{}).read)

		time.Sleep(2*time.Minute + time.Second)
		synctest.Wait()
		failed := cp.received()
		cp.answer(http.StatusNoContent)
		time.Sleep(40 * time.Second)
		synctest.Wait()
		all := cp.received()
		stop()

		nominal := []time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second, 15 * time.Second}
		require.Greater(t, len(failed), len(nominal)+1)
		for i := 1; i < len(failed); i++ {
			d := nominal[min(i-1, len(nominal)-1)]
			gap := failed[i].sent.Sub(failed[i-1].sent)
			assert.GreaterOrEqual(t, gap, d/2, "retry %d", i)
			assert.LessOrEqual(t, gap, d+check, "retry %d", i)
		}
		// A run of failures is bounded: at most one try per 7.5 s once at
		// the cap, never a retry storm.
		assert.LessOrEqual(t, len(failed), 2*60/7+4)

		taken := all[len(failed)]
		assert.Equal(t, http.StatusNoContent, taken.answer)
		require.Greater(t, len(all), len(failed)+1)
		assert.Equal(t, 16*time.Second, all[len(failed)+1].sent.Sub(taken.sent), "after one taken, the periodic interval")
	})
}

// A change not yet tried is sent at once, whatever backoff a failed report
// left: the control plane hears of a full relay within a check.
func TestReporter_Run_ChangeSkipsBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cp := &fakeControlPlane{statuses: []int{http.StatusServiceUnavailable}}
		src := &fakeLoadSource{}
		stop := testReporter(t, cp).Start(src.read)

		time.Sleep(time.Minute + time.Second) // retries at the 15 s cap by now, between two checks
		synctest.Wait()
		before := len(cp.received())
		changed := time.Now()
		src.setFull(true)
		time.Sleep(check)
		synctest.Wait()
		reports := cp.received()
		stop()

		require.Len(t, reports, before+1)
		last := reports[len(reports)-1]
		assert.True(t, last.full)
		assert.LessOrEqual(t, last.sent.Sub(changed), check)
	})
}

// When the relay stops, it reports draining once, as its last word.
func TestReporter_Run_DrainsOnStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cp := &fakeControlPlane{}
		stop := testReporter(t, cp).Start((&fakeLoadSource{}).read)

		time.Sleep(3 * time.Second)
		stop()
		stop() // a second stop does nothing

		assert.Equal(t, []string{statusServing, statusDraining}, statuses(cp.received()))
	})
}

// A relay stopped before its first report still reports draining: a relay
// of the same name that ran before it may have reported serving.
func TestReporter_Run_DrainsBeforeFirstReport(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cp := &fakeControlPlane{}
		stop := testReporter(t, cp).Start((&fakeLoadSource{}).read)

		stop()

		assert.Equal(t, []string{statusDraining}, statuses(cp.received()))
	})
}

// A report in flight when the relay stops is let finish, and draining is
// sent after it: a serving report landing after draining would undo it.
func TestReporter_Run_DrainWaitsForReportInFlight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cp := &fakeControlPlane{delay: time.Second}
		stop := testReporter(t, cp).Start((&fakeLoadSource{}).read)

		time.Sleep(2*time.Second + 500*time.Millisecond) // the first report is in flight
		stop()

		reports := cp.received()
		require.Len(t, reports, 2)
		assert.Equal(t, []string{statusServing, statusDraining}, statuses(reports))
		assert.False(t, reports[1].sent.Before(reports[0].answered), "draining is sent once serving was answered")
	})
}

// A control plane that does not answer holds the relay's shutdown at most
// the report in flight's timeout and the draining report's.
func TestReporter_Run_DrainIsBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cp := &fakeControlPlane{delay: time.Hour}
		stop := testReporter(t, cp).Start((&fakeLoadSource{}).read)

		time.Sleep(2*time.Second + 500*time.Millisecond)
		stopping := time.Now()
		stop()

		assert.LessOrEqual(t, time.Since(stopping), reportTimeout+drainTimeout)
	})
}

func TestRetry(t *testing.T) {
	tests := map[string]struct {
		failures int
		nominal  time.Duration
	}{
		"the first":      {failures: 1, nominal: 2 * time.Second},
		"the second":     {failures: 2, nominal: 4 * time.Second},
		"the third":      {failures: 3, nominal: 8 * time.Second},
		"at the cap":     {failures: 4, nominal: 15 * time.Second},
		"long past it":   {failures: 1000, nominal: 15 * time.Second},
		"past the shift": {failures: math.MaxInt, nominal: 15 * time.Second},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			rng := rand.NewChaCha8([32]byte{})
			for range 100 {
				d := retry(tt.failures, rng)
				assert.GreaterOrEqual(t, d, tt.nominal/2)
				assert.LessOrEqual(t, d, tt.nominal)
			}
		})
	}
}

// A relay that can admit no one is reported draining, from its first report
// on, and serving again at the next check once it can admit: each change is
// sent at once, not at the next 15 s.
func TestReporter_Run_Unavailable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cp := &fakeControlPlane{}
		src := &fakeLoadSource{load: Load{Unavailable: true}}
		start := time.Now()
		stop := testReporter(t, cp).Start(src.read)

		time.Sleep(3 * time.Second)
		src.setUnavailable(false) // a key set loaded
		time.Sleep(2 * time.Second)
		src.setUnavailable(true) // it went stale
		time.Sleep(2 * time.Second)
		synctest.Wait()
		reports := cp.received()
		stop()

		require.Len(t, reports, 3)
		assert.Equal(t, []string{statusDraining, statusServing, statusDraining}, statuses(reports))
		var at []time.Duration
		for _, r := range reports {
			at = append(at, r.sent.Sub(start))
		}
		assert.Equal(t, []time.Duration{2 * time.Second, 4 * time.Second, 6 * time.Second}, at)
	})
}

// While the relay can admit no one, draining is repeated every 15 s, as
// serving is, so that the control plane keeps the relay known and out of
// placement.
func TestReporter_Run_UnavailableIsPeriodic(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cp := &fakeControlPlane{}
		src := &fakeLoadSource{load: Load{Unavailable: true}}
		stop := testReporter(t, cp).Start(src.read)

		time.Sleep(40 * time.Second)
		synctest.Wait()
		reports := cp.received()
		stop()

		assert.Equal(t, []string{statusDraining, statusDraining, statusDraining}, statuses(reports))
	})
}

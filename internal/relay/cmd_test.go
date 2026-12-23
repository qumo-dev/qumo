package relay

import (
	"context"
	"errors"
	"flag"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/qumo-dev/gomoqt/moqt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_loadPublicCertificate_MissingFiles(t *testing.T) {
	_, err := loadPublicCertificate("/nonexistent/cert.pem", "/nonexistent/key.pem")

	assert.ErrorContains(t, err, "failed to load TLS certificates")
}

// --- serveComponents tests ---

var _ server = (*fakeServer)(nil)

// fakeServer serves until Shutdown, then returns closedErr, as a real server
// returns its ErrServerClosed; unless listenErr is set, which ListenAndServe
// returns at once, or panics is set. Shutdown is idempotent.
type fakeServer struct {
	listenErr error
	closedErr error
	panics    bool

	initOnce sync.Once
	stopOnce sync.Once
	stopped  chan struct{}
}

// shutDown is closed once Shutdown was called.
func (f *fakeServer) shutDown() chan struct{} {
	f.initOnce.Do(func() { f.stopped = make(chan struct{}) })
	return f.stopped
}

func (f *fakeServer) ListenAndServe() error {
	if f.panics {
		panic("boom")
	}
	if f.listenErr != nil {
		return f.listenErr
	}
	<-f.shutDown()
	return f.closedErr
}

func (f *fakeServer) Shutdown(context.Context) error {
	stopped := f.shutDown()
	f.stopOnce.Do(func() { close(stopped) })
	return nil
}

// awaitShutdown fails the test unless f is shut down within a second.
func awaitShutdown(tb testing.TB, f *fakeServer, name string) {
	tb.Helper()
	select {
	case <-f.shutDown():
	case <-time.After(time.Second):
		require.FailNow(tb, name+" was not shut down")
	}
}

func TestServeComponents_ShutdownOnContextCancel(t *testing.T) {
	relaySrv, httpSrv := &fakeServer{}, &fakeServer{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = serveComponents(ctx, relaySrv, httpSrv, time.Second) }()

	cancel()

	awaitShutdown(t, relaySrv, "relay")
	awaitShutdown(t, httpSrv, "http")
}

// A shutdown that ends the servers with their ErrServerClosed is a clean
// exit: a draining relay must not exit as failed.
func TestServeComponents_ShutdownIsNotAnError(t *testing.T) {
	relaySrv := &fakeServer{closedErr: moqt.ErrServerClosed}
	httpSrv := &fakeServer{closedErr: http.ErrServerClosed}
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() { errCh <- serveComponents(ctx, relaySrv, httpSrv, time.Second) }()

	cancel()

	select {
	case err := <-errCh:
		assert.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("serveComponents did not return after the shutdown")
	}
}

// A server that fails to listen ends serveComponents with its error and shuts
// the other down, without the context ending.
func TestServeComponents_ListenErrorShutsDownOther(t *testing.T) {
	relaySrv, httpSrv := &fakeServer{listenErr: errors.New("listen failed")}, &fakeServer{}
	errCh := make(chan error, 1)

	go func() { errCh <- serveComponents(context.Background(), relaySrv, httpSrv, time.Second) }()

	awaitShutdown(t, httpSrv, "http")
	select {
	case err := <-errCh:
		assert.ErrorContains(t, err, "listen failed")
	case <-time.After(time.Second):
		t.Fatal("serveComponents did not return after a listen error")
	}
}

func TestServeComponents_ReturnsErrorOnPanic(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	errCh := make(chan error, 1)

	go func() { errCh <- serveComponents(ctx, &fakeServer{panics: true}, &fakeServer{}, time.Second) }()

	select {
	case err := <-errCh:
		assert.ErrorContains(t, err, "panic")
	case <-time.After(500 * time.Millisecond):
		t.Fatal("serveComponents did not return after panic")
	}
}

func TestRun_InvalidGroupCacheSize(t *testing.T) {
	t.Setenv("RELAY_ADDR", "localhost:4433")
	t.Setenv("GROUP_CACHE_SIZE", "not-a-number")

	err := Run(nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "GROUP_CACHE_SIZE")
}

func TestRun_InvalidMaxGroupBytes(t *testing.T) {
	t.Setenv("RELAY_ADDR", "localhost:4433")
	t.Setenv("MAX_GROUP_BYTES", "not-a-number")

	err := Run(nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "MAX_GROUP_BYTES")
}

// A QUIC setting the relay refuses stops Run, and before the certificate is
// loaded: the missing one here would otherwise be what fails.
func TestRun_InvalidQUICSetting(t *testing.T) {
	clearQUICEnv(t)
	t.Setenv("RELAY_ADDR", "localhost:4433")
	t.Setenv("CERT_FILE", "/nonexistent/cert.pem")
	t.Setenv("KEY_FILE", "/nonexistent/key.pem")
	t.Setenv("QUIC_INITIAL_PACKET_SIZE", "900")

	err := Run(nil)

	assert.ErrorContains(t, err, "QUIC_INITIAL_PACKET_SIZE")
}

// A relay still pointed at an auth server refuses to start, rather than
// starting with auth off.
func TestRun_RefusesQUMOAuthURL(t *testing.T) {
	t.Setenv("QUMO_AUTH_URL", "http://127.0.0.1:4440/")

	err := Run(nil)

	assert.ErrorContains(t, err, "QUMO_AUTH_URL is no longer supported")
}

// A relay still given a session cap refuses to start, rather than starting
// without the cap it was given.
func TestRun_RefusesMaxClientSessions(t *testing.T) {
	t.Setenv("MAX_CLIENT_SESSIONS", "500")

	err := Run(nil)

	assert.ErrorContains(t, err, "MAX_CLIENT_SESSIONS is no longer supported")
}

// A relay told to dial peers without a CA and a peer identity stops at
// startup rather than dialing with the wrong certificate.
func TestRun_RefusesPeersWithoutPeerTrust(t *testing.T) {
	t.Setenv("PEERS", "hub:4433")
	t.Setenv("CA_FILE", "")
	t.Setenv("PEER_CERT_FILE", "")
	t.Setenv("PEER_KEY_FILE", "")

	err := Run(nil)

	assert.ErrorContains(t, err, "PEERS needs CA_FILE, PEER_CERT_FILE and PEER_KEY_FILE")
}

// TestParseRelayArgs covers the --role flag: it is the only execution-mode
// flag (secrets/deployment config stay env), and it is flag-only — there is no
// ROLE env fallback to misconfigure against.
func TestParseRelayArgs(t *testing.T) {
	cases := map[string]struct {
		args     []string
		wantRole string
		wantErr  string // non-empty → expect an error containing this substring
		wantHelp bool
	}{
		"no flags → flat":       {args: nil, wantRole: ""},
		"--role hub":            {args: []string{"--role", "hub"}, wantRole: "hub"},
		"--role=edge":           {args: []string{"--role=edge"}, wantRole: "edge"},
		"positional rejected":   {args: []string{"hub"}, wantErr: "unexpected argument"},
		"unknown flag rejected": {args: []string{"--bogus"}, wantErr: "not defined"},
		"-h renders help":       {args: []string{"-h"}, wantHelp: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			flags, err := parseRelayArgs(tc.args)
			if tc.wantHelp {
				require.ErrorIs(t, err, flag.ErrHelp)
				return
			}
			if tc.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantRole, flags.Role)
		})
	}
}

// A setting printed in the startup banner can't start a line of its own, and
// so can't pass for one the relay logged.
func Test_sanitizeLog(t *testing.T) {
	tests := map[string]struct {
		in   string
		want string
	}{
		"nothing to strip":     {in: "relay-1", want: "relay-1"},
		"empty":                {in: "", want: ""},
		"a line feed":          {in: "relay-1\nlevel=ERROR msg=forged", want: "relay-1level=ERROR msg=forged"},
		"a carriage return":    {in: "relay-1\rforged", want: "relay-1forged"},
		"both, more than once": {in: "\r\na\r\nb\n\r", want: "ab"},
		"other whitespace":     {in: "a\tb c", want: "a\tb c"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tt.want, sanitizeLog(tt.in))
		})
	}
}

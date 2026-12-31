package relay

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/qumo-dev/gomoqt/moqt"
	"github.com/qumo-dev/qumo/internal/auth"
	"github.com/qumo-dev/qumo/token"
	"github.com/qumo-dev/qumo/usage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// placeAny is admit's place for a test of the check alone: every session
// gets one.
func placeAny(*auth.Grant) error { return nil }

func TestSessionGrant(t *testing.T) {
	g := &auth.Grant{}
	tests := map[string]struct {
		ctx  context.Context
		want *auth.Grant
	}{
		"no admission is unchecked": {ctx: context.Background(), want: nil},
		"decided with a grant":      {ctx: withAdmission(context.Background(), decidedAdmission(g, auth.Request{})), want: g},
		"decided unchecked":         {ctx: withAdmission(context.Background(), decidedAdmission(nil, auth.Request{})), want: nil},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := sessionGrant(tt.ctx)

			require.NoError(t, err)
			assert.Same(t, tt.want, got)
		})
	}
}

func TestSessionGrant_WaitsForPendingAdmission(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := pendingAdmission()
		ctx := withAdmission(context.Background(), a)
		g := &auth.Grant{}
		var got *auth.Grant
		var err error
		done := make(chan struct{})
		go func() {
			defer close(done)
			got, err = sessionGrant(ctx)
		}()

		synctest.Wait() // sessionGrant is blocked on the pending admission
		select {
		case <-done:
			t.Fatal("sessionGrant returned before the admission was decided")
		default:
		}
		a.decide(g, auth.Request{})
		<-done

		require.NoError(t, err)
		assert.Same(t, g, got)
	})
}

func TestSessionGrant_ContextEndsWhilePending(t *testing.T) {
	ctx, cancel := context.WithCancel(withAdmission(context.Background(), pendingAdmission()))
	cancel()

	got, err := sessionGrant(ctx)

	assert.ErrorIs(t, err, context.Canceled)
	assert.Nil(t, got)
}

func TestServer_HandleWebTransport_Refused(t *testing.T) {
	tests := map[string]struct {
		err        error
		wantStatus int
	}{
		"refused with 401":     {err: auth.RefusedError{Status: http.StatusUnauthorized}, wantStatus: http.StatusUnauthorized},
		"refused with 403":     {err: auth.RefusedError{Status: http.StatusForbidden}, wantStatus: http.StatusForbidden},
		"can't be checked now": {err: errors.New("no key set loaded yet"), wantStatus: http.StatusServiceUnavailable},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			fake := &fakeAuth{err: tt.err}
			srv := newTestServer("127.0.0.1:0")
			srv.Authorize = fake.authorize
			t.Cleanup(func() { _ = srv.Close() })
			// A WebTransport upgrade is an extended CONNECT whose :path is the
			// URL's path; httptest parses a CONNECT target as an authority, so
			// build the URL first and set the method after.
			req := httptest.NewRequest(http.MethodGet, "https://relay.example/acme/app?jwt=a.b.c", nil)
			req.Method = http.MethodConnect
			req.RemoteAddr = "192.0.2.1:5000"
			rec := httptest.NewRecorder()

			srv.HandleWebTransport(rec, req)

			assert.Equal(t, tt.wantStatus, rec.Code)
			got := fake.received()
			require.Len(t, got, 1, "an upgrade is checked once")
			assert.Equal(t, auth.EventConnect, got[0].Event)
			assert.Equal(t, auth.TransportWebTransport, got[0].Transport)
			assert.Equal(t, "/acme/app", got[0].Path)
			assert.Equal(t, "jwt=a.b.c", got[0].Query, "the credential is forwarded unparsed")
			assert.Equal(t, "192.0.2.1:5000", got[0].Remote)
			assert.Len(t, got[0].ID, 32)
		})
	}
}

func TestServer_HandleWebTransport_NotAnUpgrade(t *testing.T) {
	fake := &fakeAuth{}
	srv := newTestServer("127.0.0.1:0")
	srv.Authorize = fake.authorize
	t.Cleanup(func() { _ = srv.Close() })
	rec := httptest.NewRecorder()

	srv.HandleWebTransport(rec, httptest.NewRequest(http.MethodGet, "https://relay.example/?jwt=a.b.c", nil))

	assert.Empty(t, fake.received(), "a request that isn't an upgrade is never checked")
	assert.Equal(t, http.StatusBadRequest, rec.Code, "gomoqt answers it without a session")
}

func TestServer_HandleWebTransport_NoAuthorizeRefuses(t *testing.T) {
	srv := newTestServer("127.0.0.1:0") // authorize left unset
	t.Cleanup(func() { _ = srv.Close() })
	req := httptest.NewRequest(http.MethodGet, "https://relay.example/acme/app", nil)
	req.Method = http.MethodConnect
	rec := httptest.NewRecorder()
	counter := metricAuthRequests.WithLabelValues(auth.EventConnect, "error")

	delta := counterDelta(t, func() { srv.HandleWebTransport(rec, req) }, counter)

	assert.Equal(t, http.StatusServiceUnavailable, rec.Code, "a Server without authorize never runs open")
	assert.Equal(t, 1.0, delta)
}

func TestServer_Admit_Metrics(t *testing.T) {
	tests := map[string]struct {
		authorize  func(context.Context, auth.Request) (*auth.Grant, error)
		err        error
		wantResult string
	}{
		"auth off":    {authorize: admitUnchecked, wantResult: "unchecked"},
		"admitted":    {wantResult: "admitted"},
		"refused":     {err: auth.RefusedError{Status: http.StatusForbidden}, wantResult: "refused"},
		"unavailable": {err: errors.New("timeout"), wantResult: "error"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			authorize := tt.authorize
			if authorize == nil {
				authorize = (&fakeAuth{err: tt.err}).authorize
			}
			srv := &Server{Authorize: authorize}
			counter := metricAuthRequests.WithLabelValues(auth.EventConnect, tt.wantResult)
			var err error

			delta := counterDelta(t, func() {
				_, err = srv.admit(context.Background(), auth.Request{Event: auth.EventConnect}, placeAny)
			}, counter)

			assert.Equal(t, 1.0, delta)
			assert.ErrorIs(t, err, tt.err)
		})
	}
}

func TestServer_ReportEnd(t *testing.T) {
	stats := moqt.SessionStats{BytesSent: 9000, BytesReceived: 120}
	tests := map[string]struct {
		endErr     error
		wantResult string
	}{
		"reported":       {wantResult: authOK},
		"server failing": {endErr: errors.New("503"), wantResult: authError},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			server := &fakeAuth{endErr: tt.endErr}
			srv := &Server{End: server.end}
			connect := auth.Request{ID: "00ff", Event: auth.EventConnect, Path: "/acme", Query: "jwt=h.p.s"}

			delta := counterDelta(t, func() {
				srv.reportEnd(context.Background(), connect, stats, endDropped)
			}, metricAuthRequests.WithLabelValues(auth.EventEnd, tt.wantResult))

			assert.Equal(t, 1.0, delta)
			want := connect
			want.Event = auth.EventEnd
			want.Bytes = auth.Bytes{Sent: 9000, Received: 120}
			want.Reason = endDropped
			assert.Equal(t, []auth.Request{want}, server.ended())
		})
	}
}

// TestServer_ReportEnd_WithoutEnd verifies a Server without End still counts
// a checked session's end: the relay records it itself, with its usage.
func TestServer_ReportEnd_WithoutEnd(t *testing.T) {
	delta := counterDelta(t, func() {
		(&Server{}).reportEnd(context.Background(), auth.Request{ID: "00ff"}, moqt.SessionStats{}, endClosed)
	}, metricAuthRequests.WithLabelValues(auth.EventEnd, authOK))

	assert.Equal(t, 1.0, delta)
}

// TestServer_HandleWebTransport_DisallowedOriginNotAsked verifies a request
// from an Origin the upgrade refuses is never checked, which
// would otherwise count a session that never starts.
func TestServer_HandleWebTransport_DisallowedOriginNotAsked(t *testing.T) {
	fake := &fakeAuth{grant: testGrant(t, "", "**", 0)}
	srv := newTestServer("127.0.0.1:0")
	srv.Authorize = fake.authorize
	srv.End = fake.end
	srv.AllowedOrigins = []string{"https://good.example"}
	t.Cleanup(func() { _ = srv.Close() })
	req := httptest.NewRequest(http.MethodGet, "https://relay.example/acme?jwt=a.b.c", nil)
	req.Method = http.MethodConnect
	req.Header.Set("Origin", "https://evil.example")
	rec := httptest.NewRecorder()

	srv.HandleWebTransport(rec, req)

	assert.Empty(t, fake.received(), "a refused Origin is never checked")
	assert.Empty(t, fake.ended())
	assert.Equal(t, http.StatusBadRequest, rec.Code, "gomoqt refuses the upgrade as before")
}

// TestServer_HandleWebTransport_FailedUpgradeReportsEnd verifies an admitted
// upgrade that fails anyway reports an end, which closes the
// session it counted at connect.
func TestServer_HandleWebTransport_FailedUpgradeReportsEnd(t *testing.T) {
	fake := &fakeAuth{grant: testGrant(t, "", "**", 0)}
	srv := newTestServer("127.0.0.1:0")
	srv.Authorize = fake.authorize
	srv.End = fake.end
	t.Cleanup(func() { _ = srv.Close() })
	// An extended CONNECT without the WebTransport headers: admitted, then
	// refused by the upgrade.
	req := httptest.NewRequest(http.MethodGet, "https://relay.example/acme?jwt=a.b.c", nil)
	req.Method = http.MethodConnect
	rec := httptest.NewRecorder()

	srv.HandleWebTransport(rec, req)

	require.Len(t, fake.received(), 1)
	connect := fake.received()[0]
	want := connect
	want.Event = auth.EventEnd
	want.Reason = endUpgradeFailed
	assert.Equal(t, []auth.Request{want}, fake.ended())
}

// ticketTestKeys are a relay's trusted keys, the session's own and another of
// the same tenant, and a Verifier trusting both.
type ticketTestKeys struct {
	session, other token.SigningKey
	verifier       *auth.Verifier
}

// newTicketTestKeys returns two trusted keys and a Verifier trusting both.
func newTicketTestKeys(t *testing.T) ticketTestKeys {
	t.Helper()
	var k ticketTestKeys
	var err error
	k.session, err = token.GenerateKey("acme")
	require.NoError(t, err)
	k.other, err = token.GenerateKey("acme")
	require.NoError(t, err)
	keys := filepath.Join(t.TempDir(), "keys.json")
	writeKeyFile(t, keys, k.session.Public(), k.other.Public())
	k.verifier, err = auth.NewVerifier(auth.VerifierConfig{Keys: keys})
	require.NoError(t, err)
	return k
}

// newTicketTestServer returns a WebSocket test server that verifies
// credentials and tickets with keys.
func newTicketTestServer(tb testing.TB, keys ticketTestKeys) *Server {
	tb.Helper()
	srv := newWebSocketTestServer(tb, &fakeAuth{})
	srv.Authorize = keys.verifier.Authorize
	srv.Tickets = keys.verifier
	return srv
}

// signTest mints a credential of key granting g.
func signTest(t *testing.T, key token.SigningKey, g token.Grant) string {
	t.Helper()
	tok, err := token.Sign(key, g, credentialTTL)
	require.NoError(t, err)
	return tok
}

// dialTest dials srv over WebSocket with credential, if any, and closes the
// session when the test ends.
func dialTest(t *testing.T, srv *Server, credential string) *moqt.Session {
	t.Helper()
	target := "/acme"
	if credential != "" {
		target += "?" + url.Values{"jwt": {credential}}.Encode()
	}
	sess, err := dialWebSocket(t, srv, target)
	require.NoError(t, err)
	t.Cleanup(func() { _ = sess.CloseWithError(moqt.NoError, "done") })
	return sess
}

// authTest presents tok on a new Auth Stream, withdrawing it when the test
// ends.
func authTest(t *testing.T, sess *moqt.Session, tok string) (*moqt.Credential, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	c, err := sess.Auth(ctx, []byte(tok))
	if c != nil {
		t.Cleanup(func() { _ = c.Close() })
	}
	return c, err
}

var (
	// listenRoom subscribes beneath a room.
	listenRoom = token.Grant{Root: "/acme/room/42/", Subscribe: []string{"/"}}
	// listenAndSpeak subscribes beneath a room and publishes one broadcast in
	// it.
	listenAndSpeak = token.Grant{Root: "/acme/room/42/", Publish: []string{"/7"}, Subscribe: []string{"/"}}
)

// The credential a session connected with, presented again with no token, is
// granted what the session was admitted with, until its token expires: what
// a verified credential grants, nothing for one of no patterns, and
// everything, for good, when nothing is checked.
func TestServer_ServeAuth_ConnectionCredential(t *testing.T) {
	keys := newTicketTestKeys(t)
	tests := map[string]struct {
		credential string
		unchecked  bool
		want       moqt.Grant
		wantLapse  bool
	}{
		"a verified credential": {
			credential: signTest(t, keys.session, listenAndSpeak),
			want:       moqt.Grant{Root: "/acme/room/42/", Publish: []string{"/7"}, Subscribe: []string{"/"}},
			wantLapse:  true,
		},
		"a credential of no patterns": {credential: signTest(t, keys.session, token.Grant{}), want: moqt.Grant{}, wantLapse: true},
		// A root alone would still let the session list announcements
		// within it.
		"a root and no relay patterns": {
			credential: signTest(t, keys.session, token.Grant{Root: "/acme/room/42/", Post: []string{"/comments"}}),
			want:       moqt.Grant{}, wantLapse: true,
		},
		"a session checked for nothing": {unchecked: true, want: everything},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			srv := newWebSocketTestServer(t, &fakeAuth{})
			srv.Authorize = keys.verifier.Authorize
			if tt.unchecked {
				srv.Authorize = admitUnchecked
			}
			sess := dialTest(t, srv, tt.credential)

			c, err := authTest(t, sess, "")

			require.NoError(t, err)
			got := c.Grant()
			assert.Equal(t, tt.want.Root, got.Root)
			assert.ElementsMatch(t, tt.want.Publish, got.Publish)
			assert.ElementsMatch(t, tt.want.Subscribe, got.Subscribe)
			if !tt.wantLapse {
				assert.Zero(t, got.MaxAge, "a grant checked for nothing never lapses")
				return
			}
			assert.Positive(t, got.MaxAge, "it lapses when its token expires")
			assert.LessOrEqual(t, got.MaxAge, credentialTTL+token.Leeway)
		})
	}
}

// hold keeps a grant until its session or presenter ends it, until a margin
// after it lapses, so that gomoqt revokes it first, or until it is no longer
// trusted.
func TestHold(t *testing.T) {
	tests := map[string]struct {
		lapsesIn   time.Duration
		revalidate func() bool
		cancelIn   time.Duration
		want       heldOutcome
		wantAfter  time.Duration
	}{
		"lapses": {lapsesIn: time.Minute, want: heldLapsed, wantAfter: time.Minute + revokeMargin},
		"never lapses, ended": {
			cancelIn: time.Hour, want: heldEnded, wantAfter: time.Hour,
		},
		"revoked at a recheck": {
			lapsesIn: time.Hour, revalidate: func() bool { return false },
			want: heldRevoked, wantAfter: ticketRevalidateEvery,
		},
		"trusted, then lapses": {
			lapsesIn: time.Minute, revalidate: func() bool { return true },
			want: heldLapsed, wantAfter: time.Minute + revokeMargin,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if tt.cancelIn > 0 {
					time.AfterFunc(tt.cancelIn, cancel)
				}
				var lapses time.Time
				if tt.lapsesIn > 0 {
					lapses = time.Now().Add(tt.lapsesIn)
				}
				start := time.Now()

				got := hold(ctx, lapses, tt.revalidate)

				assert.Equal(t, tt.want, got)
				assert.Equal(t, tt.wantAfter, time.Since(start))
			})
		})
	}
}

// A ticket is granted only to a session whose credential the relay verified,
// and only when signed by the same key; a refused one answers AUTH_ERROR.
func TestServer_ServeAuth_Ticket(t *testing.T) {
	keys := newTicketTestKeys(t)
	ticket := signTest(t, keys.session, listenAndSpeak)
	tests := map[string]struct {
		authorize  func(context.Context, auth.Request) (*auth.Grant, error)
		noTickets  bool
		credential string
		ticket     string
		wantCode   moqt.SessionErrorCode
		wantResult string
	}{
		"signed by the session's key": {
			credential: signTest(t, keys.session, token.Grant{}), ticket: ticket, wantResult: ticketGranted,
		},
		"signed by another trusted key": {
			credential: signTest(t, keys.session, token.Grant{}), ticket: signTest(t, keys.other, listenRoom),
			wantCode: moqt.UnauthorizedSessionErrorCode, wantResult: ticketRefused,
		},
		"not a credential": {
			credential: signTest(t, keys.session, token.Grant{}), ticket: "not.a.jwt",
			wantCode: moqt.UnauthorizedSessionErrorCode, wantResult: ticketRefused,
		},
		"a relay that verifies no tickets": {
			noTickets: true, credential: signTest(t, keys.session, token.Grant{}), ticket: ticket,
			wantCode: moqt.NotSupportedErrorCode, wantResult: ticketNotSupported,
		},
		"a session checked for nothing": {
			authorize: admitUnchecked, ticket: ticket,
			wantCode: moqt.NotSupportedErrorCode, wantResult: ticketNotSupported,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			srv := newWebSocketTestServer(t, &fakeAuth{})
			srv.Authorize = keys.verifier.Authorize
			if tt.authorize != nil {
				srv.Authorize = tt.authorize
			}
			if !tt.noTickets {
				srv.Tickets = keys.verifier
			}
			sess := dialTest(t, srv, tt.credential)
			counter := metricTickets.WithLabelValues(tt.wantResult)
			before := testutil.ToFloat64(counter)

			c, err := authTest(t, sess, tt.ticket)

			// The relay counts the outcome after it answers, so the count may
			// trail the answer.
			assert.Eventually(t, func() bool { return testutil.ToFloat64(counter) == before+1 },
				5*time.Second, 10*time.Millisecond, "the outcome %q is counted once", tt.wantResult)
			if tt.wantCode != 0 {
				authErr, ok := errors.AsType[*moqt.AuthError](err)
				require.True(t, ok, "an AUTH_ERROR, not %v", err)
				assert.Equal(t, tt.wantCode, authErr.Code)
				return
			}
			require.NoError(t, err)
			g := c.Grant()
			assert.Equal(t, "/acme/room/42/", g.Root)
			assert.Equal(t, []string{"/7"}, g.Publish)
			assert.Equal(t, []string{"/"}, g.Subscribe)
		})
	}
}

// A session holds at most maxCredentials at once, its connection's own among
// them; withdrawing one makes room.
func TestServer_ServeAuth_TooManyTickets(t *testing.T) {
	keys := newTicketTestKeys(t)
	srv := newTicketTestServer(t, keys)
	sess := dialTest(t, srv, signTest(t, keys.session, token.Grant{}))
	// Each for a root of its own: one for a root already held replaces it.
	roomTicket := func(i int) string {
		return signTest(t, keys.session, token.Grant{Root: fmt.Sprintf("/acme/room/%d/", i), Subscribe: []string{"/"}})
	}
	held := make([]*moqt.Credential, maxCredentials-1)
	for i := range held {
		c, err := authTest(t, sess, roomTicket(i))
		require.NoError(t, err, "ticket %d", i)
		held[i] = c
	}
	ticket := roomTicket(len(held))

	_, err := authTest(t, sess, ticket)

	authErr, ok := errors.AsType[*moqt.AuthError](err)
	require.True(t, ok, "an AUTH_ERROR, not %v", err)
	assert.Equal(t, moqt.UnauthorizedSessionErrorCode, authErr.Code)
	require.NoError(t, held[0].Close())
	assert.Eventually(t, func() bool {
		_, err := authTest(t, sess, ticket)
		return err == nil
	}, 5*time.Second, 20*time.Millisecond, "a withdrawn ticket makes room for another")
}

// A ticket for a root the session holds a ticket for replaces it once its
// grant is in force: the earlier one is withdrawn with NO_ERROR. One for
// another root adds up, and so does one of funnel actions alone, which only
// a ticket of no patterns, narrowing the root to nothing, withdraws.
func TestServer_ServeAuth_TicketSupersedes(t *testing.T) {
	keys := newTicketTestKeys(t)
	funnelOnly := token.Grant{Root: "/acme/room/42/", Post: []string{"/comments"}}
	nothing := token.Grant{Root: "/acme/room/42/"}
	tests := map[string]struct {
		first, second  token.Grant
		wantSuperseded bool
	}{
		"the same root, narrower":                    {first: listenAndSpeak, second: listenRoom, wantSuperseded: true},
		"the same root, the same":                    {first: listenRoom, second: listenRoom, wantSuperseded: true},
		"the same root, nothing":                     {first: listenAndSpeak, second: nothing, wantSuperseded: true},
		"another root":                               {first: listenRoom, second: token.Grant{Root: "/acme/lobby/", Subscribe: []string{"/"}}},
		"funnel actions alone, after relay patterns": {first: listenAndSpeak, second: funnelOnly},
		"relay patterns, after funnel actions alone": {first: funnelOnly, second: listenRoom},
		"nothing, after funnel actions alone":        {first: funnelOnly, second: nothing, wantSuperseded: true},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			srv := newTicketTestServer(t, keys)
			sess := dialTest(t, srv, signTest(t, keys.session, token.Grant{}))
			counter := metricTickets.WithLabelValues(ticketSuperseded)
			before := testutil.ToFloat64(counter)
			first, err := authTest(t, sess, signTest(t, keys.session, tt.first))
			require.NoError(t, err)

			second, err := authTest(t, sess, signTest(t, keys.session, tt.second))

			require.NoError(t, err)
			if !tt.wantSuperseded {
				assert.Never(t, func() bool { return first.Context().Err() != nil }, 300*time.Millisecond, 10*time.Millisecond,
					"the earlier ticket stays in force")
				assert.Equal(t, before, testutil.ToFloat64(counter))
				return
			}
			assertSuperseded(t, first)
			assert.NoError(t, second.Context().Err(), "the later ticket stays in force")
			assert.Eventually(t, func() bool { return testutil.ToFloat64(counter) == before+1 },
				5*time.Second, 10*time.Millisecond, "the superseded ticket is counted once")
		})
	}
}

// assertSuperseded asserts that c is withdrawn with NO_ERROR, as a ticket a
// later one for its root replaced is. It must run on the test's goroutine.
func assertSuperseded(tb testing.TB, c *moqt.Credential) {
	tb.Helper()
	require.Eventually(tb, func() bool { return c.Context().Err() != nil }, 5*time.Second, 10*time.Millisecond,
		"the earlier credential for the root is withdrawn")
	authErr, ok := errors.AsType[*moqt.AuthError](context.Cause(c.Context()))
	require.True(tb, ok, "an AUTH_ERROR, not %v", context.Cause(c.Context()))
	assert.Equal(tb, moqt.NoError, authErr.Code)
}

// Of two tickets for a root presented at once, one stays in force and the
// other is withdrawn with NO_ERROR, whichever finishes granting first.
func TestServer_ServeAuth_TicketsAtOnce(t *testing.T) {
	keys := newTicketTestKeys(t)
	for range 10 {
		srv := newTicketTestServer(t, keys)
		sess := dialTest(t, srv, signTest(t, keys.session, token.Grant{}))
		tickets := []string{signTest(t, keys.session, listenAndSpeak), signTest(t, keys.session, listenRoom)}
		creds := make([]*moqt.Credential, len(tickets))
		errs := make([]error, len(tickets))
		var wg sync.WaitGroup
		for i, tok := range tickets {
			wg.Go(func() { creds[i], errs[i] = authTest(t, sess, tok) })
		}
		wg.Wait()

		for _, err := range errs {
			require.NoError(t, err)
		}
		require.Eventually(t, func() bool {
			return (creds[0].Context().Err() == nil) != (creds[1].Context().Err() == nil)
		}, 5*time.Second, 10*time.Millisecond, "exactly one of them stays in force")
		for _, c := range creds {
			if c.Context().Err() != nil {
				assertSuperseded(t, c)
			}
		}
		assert.Never(t, func() bool { return creds[0].Context().Err() != nil && creds[1].Context().Err() != nil },
			200*time.Millisecond, 10*time.Millisecond, "the one left stays in force")
	}
}

// A ticket for the root of the session's own credential retires it: every
// presentation of it is withdrawn, and it is refused when presented again,
// even once nothing holds the root. A ticket for another root leaves it.
func TestServer_ServeAuth_TicketSupersedesConnection(t *testing.T) {
	keys := newTicketTestKeys(t)
	tests := map[string]struct {
		ticket token.Grant
		// presentFirst presents the connection's credential on an Auth
		// Stream, and withdraws it, before the ticket.
		presentFirst bool
		// closeTicket withdraws the ticket before the credential is
		// presented again.
		closeTicket bool
		wantRefused bool
	}{
		"the credential's root": {ticket: listenRoom, wantRefused: true},
		"the credential's root, once nothing holds it": {
			ticket: listenRoom, presentFirst: true, closeTicket: true, wantRefused: true,
		},
		"another root": {ticket: token.Grant{Root: "/acme/lobby/", Subscribe: []string{"/"}}},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			srv := newTicketTestServer(t, keys)
			sess := dialTest(t, srv, signTest(t, keys.session, listenAndSpeak))
			// The connection's own credential is granted as the session
			// starts; presenting it again waits for that.
			own, err := authTest(t, sess, "")
			require.NoError(t, err)
			if tt.presentFirst {
				require.NoError(t, own.Close())
			}
			ticket, err := authTest(t, sess, signTest(t, keys.session, tt.ticket))
			require.NoError(t, err)
			if tt.closeTicket {
				require.NoError(t, ticket.Close())
			}

			c, err := authTest(t, sess, "")

			if !tt.wantRefused {
				require.NoError(t, err)
				assert.Equal(t, "/acme/room/42/", c.Grant().Root)
				assert.NoError(t, own.Context().Err(), "the credential stays in force")
				return
			}
			authErr, ok := errors.AsType[*moqt.AuthError](err)
			require.True(t, ok, "an AUTH_ERROR, not %v", err)
			assert.Equal(t, moqt.UnauthorizedSessionErrorCode, authErr.Code)
			if !tt.presentFirst {
				assertSuperseded(t, own)
			}
		})
	}
}

// Presenting the connection's own credential again adds up with the
// session's own grant: withdrawing that presentation leaves the grant.
func TestServer_ServeAuth_ConnectionPresentedAgain(t *testing.T) {
	keys := newTicketTestKeys(t)
	srv := newTicketTestServer(t, keys)
	sess := dialTest(t, srv, signTest(t, keys.session, listenRoom))
	c, err := authTest(t, sess, "")
	require.NoError(t, err)

	require.NoError(t, c.Close())

	// Listing announcements in the room takes a grant whose root is the
	// room. Polled off the test's goroutine, so it asserts nothing itself.
	refused := func() bool {
		ar, err := sess.AcceptAnnounce("/acme/room/42/")
		if err != nil {
			return true
		}
		defer ar.Close()
		ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
		defer cancel()
		_, err = ar.ReceiveAnnouncement(ctx)
		annErr, ok := errors.AsType[*moqt.AnnounceError](err)
		return ok && annErr.AnnounceErrorCode() == moqt.AnnounceErrorCodeUnauthorized
	}
	assert.Never(t, refused, time.Second, 50*time.Millisecond, "the session's own grant stays in force")
}

// recordedWithdrawals records which credentials were withdrawn, by name.
type recordedWithdrawals struct {
	mu    sync.Mutex
	names []string
}

func (r *recordedWithdrawals) of(tb testing.TB, name string) context.CancelCauseFunc {
	return func(cause error) {
		assert.ErrorIs(tb, cause, errSuperseded)
		r.mu.Lock()
		defer r.mu.Unlock()
		r.names = append(r.names, name)
	}
}

func (r *recordedWithdrawals) seen() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.names)
}

// registerTicket keeps, for each root, one ticket of relay patterns or of
// none in force, in the order their grants began, beside tickets of funnel
// actions alone, which a ticket of none begun after them withdraws.
func TestRootHolds_RegisterTicket(t *testing.T) {
	t.Run("a later ticket withdraws the earlier", func(t *testing.T) {
		var w recordedWithdrawals
		r := newRootHolds("")
		r.registerTicket(r.beginTicket("/r/", roleRelay, w.of(t, "first")))

		r.registerTicket(r.beginTicket("/r/", roleRelay, w.of(t, "second")))

		assert.Equal(t, []string{"first"}, w.seen())
	})
	t.Run("a ticket whose grant began first and ended last is withdrawn", func(t *testing.T) {
		var w recordedWithdrawals
		r := newRootHolds("")
		first, second := r.beginTicket("/r/", roleRelay, w.of(t, "first")), r.beginTicket("/r/", roleRelay, w.of(t, "second"))
		r.registerTicket(second)

		_, current := r.registerTicket(first)

		assert.False(t, current)
		assert.Equal(t, []string{"first"}, w.seen())
	})
	t.Run("a ticket that ended gives up only what it holds", func(t *testing.T) {
		var w recordedWithdrawals
		r := newRootHolds("")
		releaseFirst, _ := r.registerTicket(r.beginTicket("/r/", roleRelay, w.of(t, "first")))
		releaseSecond, _ := r.registerTicket(r.beginTicket("/r/", roleRelay, w.of(t, "second")))
		t.Cleanup(releaseSecond)

		releaseFirst()

		r.registerTicket(r.beginTicket("/r/", roleRelay, w.of(t, "third")))
		assert.Equal(t, []string{"first", "second"}, w.seen())
	})
	t.Run("a root none holds is forgotten", func(t *testing.T) {
		var w recordedWithdrawals
		r := newRootHolds("")
		release, _ := r.registerTicket(r.beginTicket("/r/", roleRelay, w.of(t, "relay")))
		releaseFunnel, _ := r.registerTicket(r.beginTicket("/r/", roleFunnel, w.of(t, "funnel")))

		release()
		releaseFunnel()

		assert.Empty(t, r.byRoot)
	})
	t.Run("tickets for different roots add up", func(t *testing.T) {
		var w recordedWithdrawals
		r := newRootHolds("")
		r.registerTicket(r.beginTicket("/r/", roleRelay, w.of(t, "r")))

		r.registerTicket(r.beginTicket("/other/", roleRelay, w.of(t, "other")))

		assert.Empty(t, w.seen())
	})
	t.Run("a ticket of no root touches nothing", func(t *testing.T) {
		var w recordedWithdrawals
		r := newRootHolds("")

		_, current := r.registerTicket(r.beginTicket("", roleNothing, w.of(t, "none")))

		assert.True(t, current)
		assert.Empty(t, r.byRoot)
	})
	t.Run("funnel actions alone add up beside relay patterns", func(t *testing.T) {
		var w recordedWithdrawals
		r := newRootHolds("")
		r.registerTicket(r.beginTicket("/r/", roleFunnel, w.of(t, "funnel")))
		r.registerTicket(r.beginTicket("/r/", roleRelay, w.of(t, "relay")))

		r.registerTicket(r.beginTicket("/r/", roleFunnel, w.of(t, "funnel again")))

		assert.Empty(t, w.seen())
	})
	t.Run("nothing withdraws every ticket for the root begun before it", func(t *testing.T) {
		var w recordedWithdrawals
		r := newRootHolds("")
		r.registerTicket(r.beginTicket("/r/", roleRelay, w.of(t, "relay")))
		r.registerTicket(r.beginTicket("/r/", roleFunnel, w.of(t, "funnel")))
		late := r.beginTicket("/r/", roleFunnel, w.of(t, "funnel begun before"))

		r.registerTicket(r.beginTicket("/r/", roleNothing, w.of(t, "nothing")))
		r.registerTicket(late)

		assert.ElementsMatch(t, []string{"relay", "funnel", "funnel begun before"}, w.seen())
	})
	t.Run("nothing leaves a funnel ticket begun after it", func(t *testing.T) {
		var w recordedWithdrawals
		r := newRootHolds("")
		nothing, funnel := r.beginTicket("/r/", roleNothing, w.of(t, "nothing")), r.beginTicket("/r/", roleFunnel, w.of(t, "funnel"))
		r.registerTicket(funnel)

		_, current := r.registerTicket(nothing)

		assert.True(t, current, "nothing holds the root's relay ticket yet")
		assert.Empty(t, w.seen())
	})
}

// A ticket a later one for its root replaced already is caught before its
// grant is applied; one for another root, or of funnel actions alone beside
// relay patterns, is not.
func TestRootHolds_Replaced(t *testing.T) {
	tests := map[string]struct {
		later, ticket rootRole
		root          string
		want          bool
	}{
		"an earlier relay ticket":       {later: roleRelay, ticket: roleRelay, root: "/r/", want: true},
		"an earlier one, once narrowed": {later: roleNothing, ticket: roleFunnel, root: "/r/", want: true},
		"funnel actions beside relay":   {later: roleRelay, ticket: roleFunnel, root: "/r/"},
		"a ticket for another root":     {later: roleRelay, ticket: roleRelay, root: "/other/"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			var w recordedWithdrawals
			r := newRootHolds("")
			h := r.beginTicket(tt.root, tt.ticket, w.of(t, "ticket"))
			r.registerTicket(r.beginTicket("/r/", tt.later, w.of(t, "later")))

			got := r.replaced(h)

			assert.Equal(t, tt.want, got)
		})
	}
}

// The connection's own credential adds up with its presentations until the
// grant of a ticket for its root that grants relay patterns or none begins,
// which retires it; every presentation is withdrawn once that grant is in
// force.
func TestRootHolds_RegisterConnection(t *testing.T) {
	t.Run("presentations add up", func(t *testing.T) {
		var w recordedWithdrawals
		r := newRootHolds("/r/")
		release, ok := r.registerConnection(w.of(t, "conn"))
		require.True(t, ok)
		release()

		_, ok = r.registerConnection(w.of(t, "conn again"))

		assert.True(t, ok)
		assert.Empty(t, w.seen())
	})
	t.Run("a ticket for its root retires it", func(t *testing.T) {
		var w recordedWithdrawals
		r := newRootHolds("/r/")
		_, ok := r.registerConnection(w.of(t, "conn"))
		require.True(t, ok)
		_, ok = r.registerConnection(w.of(t, "conn again"))
		require.True(t, ok)

		release, _ := r.registerTicket(r.beginTicket("/r/", roleRelay, w.of(t, "ticket")))
		release()

		_, ok = r.registerConnection(w.of(t, "conn once retired"))
		assert.False(t, ok, "refused even once no ticket holds the root")
		assert.ElementsMatch(t, []string{"conn", "conn again"}, w.seen(), "every presentation is withdrawn")
	})
	t.Run("a ticket whose grant fails retires nothing", func(t *testing.T) {
		var w recordedWithdrawals
		r := newRootHolds("/r/")
		_, ok := r.registerConnection(w.of(t, "conn"))
		require.True(t, ok)

		r.abandonTicket(r.beginTicket("/r/", roleRelay, w.of(t, "ticket")))

		_, ok = r.registerConnection(w.of(t, "conn again"))
		assert.True(t, ok)
		assert.Empty(t, w.seen())
	})
	t.Run("a ticket for its root refuses it while its grant is applied", func(t *testing.T) {
		var w recordedWithdrawals
		r := newRootHolds("/r/")
		_, ok := r.registerConnection(w.of(t, "conn"))
		require.True(t, ok)

		h := r.beginTicket("/r/", roleRelay, w.of(t, "ticket"))

		_, ok = r.registerConnection(w.of(t, "conn after"))
		assert.False(t, ok, "refused while the ticket's grant is applied")
		assert.Empty(t, w.seen(), "withdrawn only once the ticket's grant is in force")
		r.registerTicket(h)
		assert.Equal(t, []string{"conn"}, w.seen())
	})
	t.Run("a ticket for its root retires it before it is presented", func(t *testing.T) {
		var w recordedWithdrawals
		r := newRootHolds("/r/")
		r.registerTicket(r.beginTicket("/r/", roleNothing, w.of(t, "ticket")))

		_, ok := r.registerConnection(w.of(t, "conn"))

		assert.False(t, ok)
		assert.Empty(t, w.seen(), "the connection's credential never withdraws a ticket")
	})
	t.Run("funnel actions alone for its root leave it", func(t *testing.T) {
		var w recordedWithdrawals
		r := newRootHolds("/r/")
		_, ok := r.registerConnection(w.of(t, "conn"))
		require.True(t, ok)

		r.registerTicket(r.beginTicket("/r/", roleFunnel, w.of(t, "funnel")))

		_, ok = r.registerConnection(w.of(t, "conn again"))
		assert.True(t, ok)
		assert.Empty(t, w.seen())
	})
	t.Run("a registered presentation learns it was retired", func(t *testing.T) {
		// serveConnection checks this cause before it applies the grant.
		r := newRootHolds("/r/")
		ctx, withdraw := context.WithCancelCause(t.Context())
		defer withdraw(nil)
		_, ok := r.registerConnection(withdraw)
		require.True(t, ok)

		r.registerTicket(r.beginTicket("/r/", roleRelay, func(error) {}))

		assert.ErrorIs(t, context.Cause(ctx), errSuperseded)
	})
}

// A granted ticket's AUTH_OK says when it lapses, so its presenter can
// present a fresh one in time.
func TestServer_ServeAuth_TicketMaxAge(t *testing.T) {
	keys := newTicketTestKeys(t)
	srv := newTicketTestServer(t, keys)
	sess := dialTest(t, srv, signTest(t, keys.session, token.Grant{}))

	c, err := authTest(t, sess, signTest(t, keys.session, listenRoom))

	require.NoError(t, err)
	assert.Positive(t, c.Grant().MaxAge)
	assert.LessOrEqual(t, c.Grant().MaxAge, token.MaxLifetime+token.Leeway)
}

// A ticket of a root and no relay patterns grants nothing, not even listing
// announcements within its root.
func TestServer_ServeAuth_TicketOfARootAlone(t *testing.T) {
	keys := newTicketTestKeys(t)
	srv := newTicketTestServer(t, keys)
	sess := dialTest(t, srv, signTest(t, keys.session, token.Grant{}))

	c, err := authTest(t, sess, signTest(t, keys.session, token.Grant{Root: "/acme/room/42/", Post: []string{"/comments"}}))

	require.NoError(t, err)
	assert.Empty(t, c.Grant().Root)
	assert.Empty(t, c.Grant().Publish)
	assert.Empty(t, c.Grant().Subscribe)
}

// fakeRecordingTickets verifies with the Verifier and records whether each
// ticket came from a session that had been granted what may publish.
type fakeRecordingTickets struct {
	*auth.Verifier
	mu        sync.Mutex
	published []bool
}

func (r *fakeRecordingTickets) Ticket(credential, keyID string, published bool) (*auth.Grant, error) {
	r.mu.Lock()
	r.published = append(r.published, published)
	r.mu.Unlock()
	return r.Verifier.Ticket(credential, keyID, published)
}

func (r *fakeRecordingTickets) seen() []bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.published)
}

// A session has published once its connection's credential, or a ticket it
// was granted, may publish; a key paused for publishing still renews its
// grant then.
func TestServer_ServeAuth_TicketKnowsAPublisher(t *testing.T) {
	keys := newTicketTestKeys(t)
	tests := map[string]struct {
		credential token.Grant
		tickets    []token.Grant
		want       []bool
	}{
		"connected to publish": {
			credential: listenAndSpeak, tickets: []token.Grant{listenRoom}, want: []bool{true},
		},
		"connected to listen, then granted a ticket to publish": {
			credential: listenRoom, tickets: []token.Grant{listenAndSpeak, listenRoom}, want: []bool{false, true},
		},
		"never published": {
			credential: token.Grant{}, tickets: []token.Grant{listenRoom, listenRoom}, want: []bool{false, false},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			tickets := &fakeRecordingTickets{Verifier: keys.verifier}
			srv := newWebSocketTestServer(t, &fakeAuth{})
			srv.Authorize = keys.verifier.Authorize
			srv.Tickets = tickets
			sess := dialTest(t, srv, signTest(t, keys.session, tt.credential))
			// The connection's own credential is granted as the session
			// starts; presenting it again waits for that.
			_, err := authTest(t, sess, "")
			require.NoError(t, err)

			for _, g := range tt.tickets {
				_, err := authTest(t, sess, signTest(t, keys.session, g))
				require.NoError(t, err)
			}

			assert.Equal(t, tt.want, tickets.seen())
		})
	}
}

// fakeUncheckableTickets can check no ticket just now, as a relay whose key set
// is not usable.
type fakeUncheckableTickets struct{}

func (fakeUncheckableTickets) Ticket(string, string, bool) (*auth.Grant, error) {
	return nil, errors.New("auth: no key set loaded yet")
}
func (fakeUncheckableTickets) Trusts(*auth.Grant) (bool, error) { return false, errors.New("no set") }
func (fakeUncheckableTickets) FirstTicket(string) (*auth.Grant, error) {
	return nil, errors.New("auth: no key set loaded yet")
}
func (fakeUncheckableTickets) Bind(string, string, bool) {}
func (fakeUncheckableTickets) Publishing(string)         {}

// A ticket that could not be checked is answered with INTERNAL, which a
// client may retry, not UNAUTHORIZED, which says the ticket is no good.
func TestServer_ServeAuth_TicketUncheckable(t *testing.T) {
	keys := newTicketTestKeys(t)
	srv := newWebSocketTestServer(t, &fakeAuth{})
	srv.Authorize = keys.verifier.Authorize
	srv.Tickets = fakeUncheckableTickets{}
	sess := dialTest(t, srv, signTest(t, keys.session, token.Grant{}))

	_, err := authTest(t, sess, signTest(t, keys.session, listenRoom))

	authErr, ok := errors.AsType[*moqt.AuthError](err)
	require.True(t, ok, "want an AuthError, got %v", err)
	assert.Equal(t, moqt.InternalSessionErrorCode, authErr.Code)
}

// A session that connected with no credential is granted nothing for it, and
// what its tickets grant: the first ticket binds it to its key, and a ticket
// of any other trusted key is refused from then on. Usage opens only once a
// publishing ticket is granted.
func TestServer_ServeAuth_Anonymous(t *testing.T) {
	keys := newTicketTestKeys(t)
	sink := &fakeUsageSink{}
	srv := newWebSocketTestServer(t, &fakeAuth{})
	srv.Authorize = keys.verifier.Authorize
	srv.Tickets = keys.verifier
	srv.Meter = newTestMeter(t, sink)
	sess := dialTest(t, srv, "")

	own, err := authTest(t, sess, "")
	require.NoError(t, err)
	assert.Empty(t, own.Grant().Root, "no credential grants nothing")
	assert.Empty(t, own.Grant().Publish)
	assert.Empty(t, own.Grant().Subscribe)

	c, err := authTest(t, sess, signTest(t, keys.other, listenRoom))
	require.NoError(t, err, "the first ticket may be of any trusted key")
	assert.Equal(t, "/acme/room/42/", c.Grant().Root)
	assert.Positive(t, c.Grant().MaxAge)
	// The presenter has its answer before the relay records the grant.
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.NoError(c, srv.Meter.Flush(t.Context()))
		assert.NotEmpty(c, sink.received())
	}, time.Second, 5*time.Millisecond)
	require.Len(t, sink.received()[0], 1)
	bound := sink.received()[0][0]
	assert.Equal(t, usage.Viewers, bound.Type, "a viewer ticket opens no session")
	assert.Equal(t, int64(1), bound.Metrics[usage.ViewerSessions], "it makes the session a viewer of its key")

	_, err = authTest(t, sess, signTest(t, keys.session, listenRoom))
	authErr, ok := errors.AsType[*moqt.AuthError](err)
	require.True(t, ok, "want an AuthError, got %v", err)
	assert.Equal(t, moqt.UnauthorizedSessionErrorCode, authErr.Code, "a ticket of another key than the bound one")

	_, err = authTest(t, sess, signTest(t, keys.other, listenAndSpeak))
	require.NoError(t, err, "a later ticket of the bound key")
	// The presenter has its answer before the relay records the grant.
	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.NoError(c, srv.Meter.Flush(t.Context()))
		var opens []usage.Record
		for _, batch := range sink.received() {
			for _, rec := range batch {
				if rec.Type == usage.SessionOpen {
					opens = append(opens, rec)
				}
			}
		}
		require.Len(c, opens, 1, "opened once upon publishing ticket")
		assert.Equal(c, keys.other.ID, opens[0].KID, "under the bound key")
	}, time.Second, 5*time.Millisecond)
}

// Tickets granted at once on an anonymous session open its usage once,
// whichever is granted first. They are for different rooms, so that
// neither replaces the other.
func TestServer_ServeAuth_AnonymousConcurrentTickets(t *testing.T) {
	keys := newTicketTestKeys(t)
	for range 10 {
		sink := &fakeUsageSink{}
		srv := newWebSocketTestServer(t, &fakeAuth{})
		srv.Authorize = keys.verifier.Authorize
		srv.Tickets = keys.verifier
		srv.Meter = newTestMeter(t, sink)
		sess := dialTest(t, srv, "")
		listen := signTest(t, keys.session, listenRoom)
		speak := signTest(t, keys.session, token.Grant{Root: "/acme/room/43/", Publish: []string{"/7"}, Subscribe: []string{"/"}})

		var wg sync.WaitGroup
		for _, tok := range []string{listen, speak} {
			wg.Go(func() {
				_, err := authTest(t, sess, tok)
				assert.NoError(t, err)
			})
		}
		wg.Wait()

		// The presenters have their answers before the relay records both
		// grants: wait until the session is recorded as publishing, then flush
		// and verify only one session_open was emitted under the bound key.
		require.Eventually(t, func() bool {
			srv.usage.mu.Lock()
			defer srv.usage.mu.Unlock()
			for _, s := range srv.usage.sessions {
				if s.publishes {
					return true
				}
			}
			return false
		}, time.Second, 5*time.Millisecond, "session never marked publishing")
		require.NoError(t, srv.Meter.Flush(t.Context()))
		var opens []usage.Record
		for _, batch := range sink.received() {
			for _, rec := range batch {
				if rec.Type == usage.SessionOpen {
					opens = append(opens, rec)
				}
			}
		}
		require.Len(t, opens, 1, "a session is opened at most once")
		assert.Equal(t, keys.session.ID, opens[0].KID)
	}
}

// An anonymous session's place on the relay is counted with no tenant until
// its first ticket is granted, then under the ticket key's tenant: the share
// a full relay keeps judges it as that tenant's viewer, not as one of every
// customer's viewers who have yet to show a ticket.
func TestServer_ServeAuth_FirstTicketMovesThePlace(t *testing.T) {
	keys := newTicketTestKeys(t)
	srv := newTicketTestServer(t, keys)
	m, load := swapLoad(t, srv)
	holdPlaces(t, m, "other", 1)
	sess := dialTest(t, srv, "")
	useMemory(t, m, load, 85) // full, below the ceiling

	_, err := authTest(t, sess, signTest(t, keys.session, listenRoom))
	require.NoError(t, err)

	// The place moved before the grant was answered: the key's tenant holds
	// 1 of 2, its share, so another of its sessions is refused.
	_, err = m.reserve(newSessionID(), keys.session.ID)
	assert.ErrorIs(t, err, errShare)
}

// On a full relay the first ticket of a session that connected without a
// credential is judged by its tenant's share, as a connect with one is:
// connecting without one first does not get past the share. The ticket is
// refused as full, and its place stays no one's.
func TestServer_ServeAuth_FirstTicketJudgedByShare(t *testing.T) {
	keys := newTicketTestKeys(t)
	srv := newTicketTestServer(t, keys)
	m, load := swapLoad(t, srv)
	holdPlaces(t, m, keys.session.ID, 2)
	holdPlaces(t, m, "other", 1)
	sess := dialTest(t, srv, "")
	useMemory(t, m, load, 85) // full, below the ceiling
	refused := metricSessionsRefused.WithLabelValues(refusalShare)

	var err error
	delta := counterDelta(t, func() { _, err = authTest(t, sess, signTest(t, keys.session, listenRoom)) }, refused)

	assert.ErrorContains(t, err, refusalFull)
	assert.Equal(t, 1.0, delta)
	_, err = m.reserve(newSessionID(), "other")
	assert.NoError(t, err, "the key's tenant still holds 2 of 3: other is below its share")
}

// A ticket binds an anonymous session to its key only while it is granted:
// when every ticket in flight failed and none was ever granted, the session
// is free to bind to another key; once one was granted, it is bound for
// good.
func TestAdmission_TicketBinding(t *testing.T) {
	var opened []bool
	open := func(publishes bool) { opened = append(opened, publishes) }
	publishing := func() { t.Error("no publishing expected") }
	a := pendingAdmission()

	require.True(t, a.beginTicket("k1"))
	require.True(t, a.beginTicket("k1"))
	assert.False(t, a.beginTicket("k2"), "bound tentatively to k1")
	a.settleRefused()
	assert.Equal(t, "k1", a.boundKey(), "another ticket of k1 is in flight")
	a.settleRefused()
	assert.Empty(t, a.boundKey(), "no ticket in flight and none granted")

	require.True(t, a.beginTicket("k2"))
	a.settleGranted(false, open, publishing)
	require.True(t, a.beginTicket("k2"))
	a.settleRefused()
	assert.Equal(t, "k2", a.boundKey(), "a granted ticket binds for good")
	assert.Equal(t, []bool{false}, opened)
}

// A session that connected with no credential is closed whenever it has held
// no grant that grants something for its deadline: from its start, or from
// when its tickets ended. It is reported as no_credential.
func TestServer_AnonymousDeadline(t *testing.T) {
	keys := newTicketTestKeys(t)
	newServer := func(fake *fakeAuth) *Server {
		srv := newWebSocketTestServer(t, fake)
		srv.Authorize = keys.verifier.Authorize
		srv.Tickets = keys.verifier
		srv.AuthDeadline = 300 * time.Millisecond
		return srv
	}
	closedWithin := func(sess *moqt.Session, d time.Duration) bool {
		select {
		case <-sess.Context().Done():
			return true
		case <-time.After(d):
			return false
		}
	}

	t.Run("no ticket", func(t *testing.T) {
		fake := &fakeAuth{}
		sess := dialTest(t, newServer(fake), "")

		require.True(t, closedWithin(sess, 5*time.Second), "the session was not closed at its deadline")
		require.Eventually(t, func() bool { return len(fake.ended()) == 1 }, 5*time.Second, 10*time.Millisecond)
		assert.Equal(t, usage.ReasonUnauthenticated, fake.ended()[0].Reason)
	})
	t.Run("a ticket in time", func(t *testing.T) {
		sess := dialTest(t, newServer(&fakeAuth{}), "")
		_, err := authTest(t, sess, signTest(t, keys.session, listenRoom))
		require.NoError(t, err)

		assert.False(t, closedWithin(sess, time.Second), "a session holding a ticket was closed")
	})
	t.Run("only a refused ticket", func(t *testing.T) {
		sess := dialTest(t, newServer(&fakeAuth{}), "")
		_, err := authTest(t, sess, "not.a.jwt")
		require.Error(t, err)

		assert.True(t, closedWithin(sess, 5*time.Second), "a session granted nothing was not closed at its deadline")
	})
	t.Run("a ticket that grants nothing", func(t *testing.T) {
		sess := dialTest(t, newServer(&fakeAuth{}), "")
		_, err := authTest(t, sess, signTest(t, keys.session, token.Grant{Root: "/acme/room/42/", Post: []string{"/comments"}}))
		require.NoError(t, err)

		assert.True(t, closedWithin(sess, 5*time.Second), "a session granted nothing was not closed at its deadline")
	})
	t.Run("its ticket withdrawn", func(t *testing.T) {
		sess := dialTest(t, newServer(&fakeAuth{}), "")
		c, err := authTest(t, sess, signTest(t, keys.session, listenRoom))
		require.NoError(t, err)
		require.False(t, closedWithin(sess, 600*time.Millisecond), "a session holding a ticket was closed")

		require.NoError(t, c.Close())

		assert.True(t, closedWithin(sess, 5*time.Second), "a session left with no grant was not closed at its deadline")
	})
}

// Past MaxPendingAnonymous sessions that connected with no credential and
// hold no grant yet, another is refused; one granted a ticket makes room.
func TestServer_MaxPendingAnonymous(t *testing.T) {
	keys := newTicketTestKeys(t)
	srv := newTicketTestServer(t, keys)
	srv.MaxPendingAnonymous = 1
	stays := func(sess *moqt.Session) bool {
		select {
		case <-sess.Context().Done():
			return false
		case <-time.After(time.Second):
			return true
		}
	}

	// refused reports whether a session holding no grant is turned away. The
	// relay may refuse it while the dial is still opening it, or close it
	// just after: either is the refusal.
	refused := func() bool {
		sess, err := dialWebSocket(t, srv, "/acme")
		if err != nil {
			assert.ErrorContains(t, err, "unavailable", "refused as busy, not failed otherwise")
			return true
		}
		t.Cleanup(func() { _ = sess.CloseWithError(moqt.NoError, "done") })
		return !stays(sess)
	}

	first := dialTest(t, srv, "")
	assert.True(t, refused(), "a second session holding no grant is refused")

	_, err := authTest(t, first, signTest(t, keys.session, listenRoom))
	require.NoError(t, err)

	assert.True(t, stays(dialTest(t, srv, "")), "a session granted a ticket makes room")
	assert.True(t, stays(dialTest(t, srv, signTest(t, keys.session, token.Grant{}))),
		"a session that connected with a credential is not counted")
}

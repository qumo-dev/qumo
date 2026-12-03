//go:build integration

package integration

import (
	"net/http"
	"testing"
	"time"

	"github.com/qumo-dev/gomoqt/moqt"
	"github.com/qumo-dev/qumo/internal/auth"
	"github.com/qumo-dev/qumo/internal/relay"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// assertEndedBy asserts that the relay closed sess with Unauthorized and
// reason, which a client reads through moqt.Cause on either transport.
func assertEndedBy(t *testing.T, sess *moqt.Session, reason string) {
	t.Helper()
	var sessErr *moqt.SessionError
	require.ErrorAs(t, moqt.Cause(sess.Context()), &sessErr)
	assert.Equal(t, moqt.UnauthorizedSessionErrorCode, sessErr.SessionErrorCode())
	assert.Equal(t, reason, sessErr.ErrorMessage)
	assert.True(t, sessErr.Remote)
}

// TestRelay_RevalidateRefusedEndsSession verifies a live session is ended
// when it is refused at a revalidate, which is how key revocation reaches
// sessions already running, and that the client sees why: Unauthorized with
// the reason "refused", over WebTransport as over native QUIC.
func TestRelay_RevalidateRefusedEndsSession(t *testing.T) {
	// The two ways a client connects, each with a credential.
	transports := map[string]func(addr string) string{
		"WebTransport": func(addr string) string { return "https://" + addr + "/acme?jwt=h.p.s" },
		"native QUIC":  func(addr string) string { return nativeURL(addr) + "/acme?jwt=h.p.s" },
	}
	for name, url := range transports {
		t.Run(name, func(t *testing.T) {
			server := &fakeAuth{
				grant:         testGrant(t, "", "acme/**", time.Second),
				revalidateErr: auth.RefusedError{Status: http.StatusForbidden},
			}
			addr, _ := startAuthRelay(t, server.authorize, nil)

			sess := dialOver(t, url(addr), nil, moqt.NewTrackMux(0))

			require.Eventually(t, func() bool { return sess.Context().Err() != nil },
				5*time.Second, 50*time.Millisecond, "a refused revalidate did not end the session")
			assertEndedBy(t, sess, "refused")
		})
	}
}

// TestRelay_SessionEndReport verifies the relay reports the end of a checked
// session to End: the connect request's id, why it ended, and its
// final byte totals.
func TestRelay_SessionEndReport(t *testing.T) {
	tests := map[string]struct {
		revalidate    time.Duration
		revalidateErr error
		closeByClient bool
		wantReason    string
	}{
		// No revalidate: the client closes first.
		"the client closes": {closeByClient: true, wantReason: "closed"},
		"revalidate refused": {
			revalidate:    time.Second,
			revalidateErr: auth.RefusedError{Status: http.StatusForbidden},
			wantReason:    "refused",
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			server := &fakeAuth{
				grant:         testGrant(t, "", "acme/**", tt.revalidate),
				revalidateErr: tt.revalidateErr,
			}
			addr, _ := startAuthRelay(t, server.authorize, nil, func(s *relay.Server) { s.End = server.end })

			sess := dialOver(t, nativeURL(addr)+"/acme?jwt=h.p.s", nil, moqt.NewTrackMux(0))
			if tt.closeByClient {
				// Close once the relay has admitted the session: one closed
				// before its connect never started, so it has no end.
				require.Eventually(t, func() bool { return len(server.received()) > 0 },
					5*time.Second, 25*time.Millisecond, "no connect")
				require.NoError(t, sess.CloseWithError(moqt.NoError, "done"))
			}

			// The readiness probes' sessions may report too; ours is the one
			// that connected with the credential.
			var end auth.Request
			require.Eventually(t, func() bool {
				var ok bool
				end, ok = endFor(server, "jwt=h.p.s")
				return ok
			}, 5*time.Second, 25*time.Millisecond, "no end report")
			connect := connectFor(t, server.received(), end.ID)
			assert.Equal(t, auth.EventEnd, end.Event)
			assert.Equal(t, tt.wantReason, end.Reason)
			assert.Equal(t, connect.Path, end.Path, "end re-sends the connect request")
			assert.Positive(t, end.Bytes.Sent, "SETUP alone sends bytes")
			assert.Positive(t, end.Bytes.Received)
		})
	}
}

// endFor returns the end report of the session that connected with query.
func endFor(server *fakeAuth, query string) (auth.Request, bool) {
	for _, end := range server.ended() {
		if end.Query == query {
			return end, true
		}
	}
	return auth.Request{}, false
}

// connectFor returns the connect request with id among requests.
func connectFor(t *testing.T, requests []auth.Request, id string) auth.Request {
	t.Helper()
	for _, req := range requests {
		if req.ID == id && req.Event == auth.EventConnect {
			return req
		}
	}
	t.Fatalf("no connect request with id %q", id)
	return auth.Request{}
}

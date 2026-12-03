package hls

import (
	"crypto/tls"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/qumo-dev/qumo/internal/devcert"
	"github.com/qumo-dev/qumo/internal/relay"
	"github.com/qumo-dev/qumo/token"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// relayTLSConfig is tlsclient.Apply (whose cases tlsclient's tests cover) on a
// TLS 1.3 floor; what is the egress's own is the floor and that a CA file
// tlsclient refuses stops the dial.
func TestRelayTLSConfig(t *testing.T) {
	tc, err := relayTLSConfig("", false)
	require.NoError(t, err)
	assert.Equal(t, uint16(tls.VersionTLS13), tc.MinVersion)

	_, err = relayTLSConfig(filepath.Join(t.TempDir(), "absent.pem"), false)
	assert.Error(t, err, "a CA file that does not load is an error, not the system roots")
}

func TestFeedConfig_Validate(t *testing.T) {
	ca, err := devcert.NewCA("relay-ca", time.Hour)
	require.NoError(t, err)
	peerCert, peerKey := writeLeaf(t, ca, devcert.Leaf{CommonName: "egress-1", DNSNames: []string{relay.PeeringName}, Validity: time.Hour})
	unnamedCert, unnamedKey := writeLeaf(t, ca, devcert.Leaf{CommonName: "egress-2", Validity: time.Hour})
	key, err := token.GenerateKey("hls")
	require.NoError(t, err)
	whole, err := token.GenerateKey("")
	require.NoError(t, err)

	tests := map[string]struct {
		cfg     feedConfig
		wantErr string
	}{
		"no client certificate":     {cfg: feedConfig{relayURL: "https://relay:4433"}},
		"a credential in the query": {cfg: feedConfig{relayURL: "https://relay:4433/live?jwt=h.p.s"}},
		"a malformed URL":           {cfg: feedConfig{relayURL: "moqt://[bad/live"}, wantErr: "invalid URL"},
		"a peer certificate over native QUIC": {
			cfg: feedConfig{relayURL: "moqt://relay:4433", certFile: peerCert, keyFile: peerKey},
		},
		"a peer certificate over WebTransport": {
			cfg:     feedConfig{relayURL: "https://relay:4433", certFile: peerCert, keyFile: peerKey},
			wantErr: "moqt://",
		},
		"cert without key": {cfg: feedConfig{relayURL: "moqt://relay:4433", certFile: peerCert}, wantErr: "together"},
		"key without cert": {cfg: feedConfig{relayURL: "moqt://relay:4433", keyFile: peerKey}, wantErr: "together"},
		"a certificate without the peering name": {
			cfg:     feedConfig{relayURL: "moqt://relay:4433", certFile: unnamedCert, keyFile: unnamedKey},
			wantErr: "peering name",
		},
		"a certificate that doesn't load": {
			cfg:     feedConfig{relayURL: "moqt://relay:4433", certFile: "absent.pem", keyFile: "absent.key"},
			wantErr: "RELAY_CERT_FILE",
		},
		"a peer certificate beside a credential": {
			cfg:     feedConfig{relayURL: "moqt://relay:4433/?jwt=h.p.s", certFile: peerCert, keyFile: peerKey},
			wantErr: "never reads",
		},
		"a peer certificate beside a signing key": {
			cfg:     feedConfig{relayURL: "moqt://relay:4433", certFile: peerCert, keyFile: peerKey, signingKey: &key},
			wantErr: "set one",
		},
		// The egress subscribes beneath announcePrefix and at the stripped
		// broadcast path, which only a whole-namespace key covers.
		"a signing key confined to a prefix": {
			cfg:     feedConfig{relayURL: "https://relay:4433", signingKey: &key},
			wantErr: "whole namespace",
		},
		"a whole-namespace signing key": {
			cfg: feedConfig{relayURL: "https://relay:4433", signingKey: &whole},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			err := tt.cfg.validate()

			if tt.wantErr != "" {
				assert.ErrorContains(t, err, tt.wantErr)
				return
			}
			assert.NoError(t, err)
		})
	}
}

// TestFeedConfig_Validate_MalformedURLHidesCredential verifies a RELAY_URL
// that doesn't parse is reported without quoting it: url.Parse's error would
// quote its whole input, credential included.
func TestFeedConfig_Validate_MalformedURLHidesCredential(t *testing.T) {
	cfg := feedConfig{relayURL: "moqt://[bad/live?jwt=h.p.s"}

	err := cfg.validate()

	require.Error(t, err)
	assert.NotContains(t, err.Error(), "jwt=h.p.s")
}

// writeLeaf issues leaf from ca and writes it and its key as PEM files.
func writeLeaf(tb testing.TB, ca *devcert.CA, leaf devcert.Leaf) (certFile, keyFile string) {
	tb.Helper()
	cert, err := ca.Issue(leaf)
	require.NoError(tb, err)
	certPEM, keyPEM, err := devcert.EncodePEM(cert)
	require.NoError(tb, err)
	dir := tb.TempDir()
	certFile, keyFile = filepath.Join(dir, "leaf.crt"), filepath.Join(dir, "leaf.key")
	require.NoError(tb, os.WriteFile(certFile, certPEM, 0o600))
	require.NoError(tb, os.WriteFile(keyFile, keyPEM, 0o600))
	return certFile, keyFile
}

func TestFeedConfig_Target(t *testing.T) {
	whole, err := token.GenerateKey("")
	require.NoError(t, err)

	t.Run("without a signing key the URL is dialed as it is", func(t *testing.T) {
		cfg := feedConfig{relayURL: "https://relay:4433/?jwt=h.p.s"}

		got, _, err := cfg.target()

		require.NoError(t, err)
		assert.Equal(t, cfg.relayURL, got)
	})

	t.Run("a signing key replaces the credential with a subscribe-only one", func(t *testing.T) {
		cfg := feedConfig{relayURL: "https://relay:4433/?jwt=h.p.s&x=1", signingKey: &whole}

		got, _, err := cfg.target()

		require.NoError(t, err)
		u, err := url.Parse(got)
		require.NoError(t, err)
		assert.Equal(t, "1", u.Query().Get("x"), "the rest of the query is kept")
		claims, err := token.Verify(u.Query().Get("jwt"), map[string]token.Key{whole.ID: whole.Public()}, time.Now())
		require.NoError(t, err)
		g := claims.Grant
		assert.Equal(t, token.Grant{Root: "/", Subscribe: []string{"/"}}, g)
		assert.True(t, g.Allows(token.ActionSubscribe, ".hls/live/cam1"), "announcements")
		assert.True(t, g.Allows(token.ActionSubscribe, "live/cam1"), "the broadcasts they name")
		assert.False(t, g.Allows(token.ActionPublish, "live/cam1"), "it publishes nothing")
	})

	t.Run("each connect signs a new one", func(t *testing.T) {
		cfg := feedConfig{relayURL: "https://relay:4433", signingKey: &whole}

		first, _, err := cfg.target()
		require.NoError(t, err)
		second, _, err := cfg.target()
		require.NoError(t, err)

		assert.NotEqual(t, first, second)
	})
}

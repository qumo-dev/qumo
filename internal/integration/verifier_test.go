//go:build integration

package integration

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/qumo-dev/gomoqt/moqt"
	"github.com/stretchr/testify/require"

	"github.com/qumo-dev/qumo/internal/auth"
	"github.com/qumo-dev/qumo/internal/ingest"
	"github.com/qumo-dev/qumo/token"
)

// verifierFor returns a Verifier trusting keys, as a key set lists them.
func verifierFor(t *testing.T, keys ...token.Key) *auth.Verifier {
	t.Helper()
	set, err := token.MarshalKeySet(keys...)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "keys.json")
	require.NoError(t, os.WriteFile(path, set, 0o600))
	v, err := auth.NewVerifier(auth.VerifierConfig{Keys: path})
	require.NoError(t, err)
	return v
}

// verifyingAuthorizer checks each push against verifier's key set as the
// relay does, as qumo rtmp's own authorizer with QUMO_AUTH_KEYS does.
func verifyingAuthorizer(verifier *auth.Verifier) ingest.PublishAuthorizer {
	return func(credential string, path moqt.BroadcastPath) (ingest.Permission, error) {
		g, err := verifier.Check(credential, token.ActionPublish, path)
		if err != nil {
			return ingest.Permission{}, err
		}
		if !g.Allows(token.ActionPublish, path) {
			return ingest.Permission{}, fmt.Errorf("may not publish %s", path)
		}
		return ingest.Permission{Lapses: g.Expires(), KeyID: g.KeyID()}, nil
	}
}

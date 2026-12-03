package rtsp

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseAuthChallenge(t *testing.T) {
	tests := map[string]struct {
		header     string
		scheme     string
		paramVals  map[string]string
		wantParams int
	}{
		"digest quoted": {
			header:    `Digest realm="testrealm@host.com", nonce="dcd98b7102dd2f0e8b11d0f600bfb0c093", qop="auth", algorithm=MD5`,
			scheme:    "digest",
			paramVals: map[string]string{"realm": "testrealm@host.com", "nonce": "dcd98b7102dd2f0e8b11d0f600bfb0c093", "qop": "auth", "algorithm": "MD5"},
		},
		"digest unquoted": {
			header:    `Digest realm=test, nonce=abc, algorithm=MD5`,
			scheme:    "digest",
			paramVals: map[string]string{"realm": "test", "nonce": "abc"},
		},
		"basic": {
			header:    `Basic realm="cam"`,
			scheme:    "basic",
			paramVals: map[string]string{"realm": "cam"},
		},
		"unknown scheme": {
			header: `Bearer xyz`,
		},
		"empty": {},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			ch, ok := ParseAuthChallenge(tc.header)
			if tc.scheme == "" {
				assert.False(t, ok)
				return
			}
			require.True(t, ok)
			assert.Equal(t, tc.scheme, ch.Scheme)
			for k, v := range tc.paramVals {
				assert.Equal(t, v, ch.Params[k], "param %s", k)
			}
		})
	}
}

func TestBuildAuthorization_Basic(t *testing.T) {
	cred := Credentials{Username: "admin", Password: "secret"}
	ch := AuthChallenge{Scheme: "basic", Params: map[string]string{"realm": "cam"}}
	got, err := BuildAuthorization("DESCRIBE", "rtsp://host/path", cred, ch)
	require.NoError(t, err)
	// base64("admin:secret") = "YWRtaW46c2VjcmV0"
	assert.Equal(t, "Basic YWRtaW46c2VjcmV0", got)
}

// TestBuildAuthorization_Digest_RFC2617 checks the qop=auth response against
// the RFC 2617 §3.5 example. The client picks a random cnonce, so the test
// first pins the formula to the RFC's published response, then recomputes it
// with the cnonce the header carries and requires the header's response to
// match.
//
// RFC 2617 example values:
//
//	M = "GET", uri = "/dir/index.html"
//	user = "Mufasa", pass = "Circle Of Life", realm = "testrealm@host.com"
//	nonce = "dcd98b7102dd2f0e8b11d0f600bfb0c093", nc = "00000001"
//	cnonce = "0a4f113b", qop = "auth"
//	expected response = "6629fae49393a05397450978507c4ef1"
func TestBuildAuthorization_Digest_RFC2617(t *testing.T) {
	const (
		user   = "Mufasa"
		pass   = "Circle Of Life"
		realm  = "testrealm@host.com"
		nonce  = "dcd98b7102dd2f0e8b11d0f600bfb0c093"
		method = "GET"
		uri    = "/dir/index.html"
	)
	ha1 := md5hex(user + ":" + realm + ":" + pass)
	ha2 := md5hex(method + ":" + uri)
	response := func(cnonce string) string {
		return md5hex(ha1 + ":" + nonce + ":00000001:" + cnonce + ":auth:" + ha2)
	}
	require.Equal(t, "6629fae49393a05397450978507c4ef1", response("0a4f113b"),
		"digest response must match the RFC 2617 §3.5 example")

	cred := Credentials{Username: user, Password: pass}
	ch := AuthChallenge{Scheme: "digest", Params: map[string]string{
		"realm": realm, "nonce": nonce, "qop": "auth", "algorithm": "MD5",
	}}
	got, err := BuildAuthorization(method, uri, cred, ch)
	require.NoError(t, err)

	header, ok := ParseAuthChallenge(got)
	require.True(t, ok)
	cnonce := header.Params["cnonce"]
	assert.NotEmpty(t, cnonce)
	assert.Equal(t, map[string]string{
		"username":  user,
		"realm":     realm,
		"nonce":     nonce,
		"uri":       uri,
		"qop":       "auth",
		"nc":        "00000001",
		"cnonce":    cnonce,
		"response":  response(cnonce),
		"algorithm": "MD5",
	}, header.Params)
}

func TestBuildAuthorization_Digest_Legacy_NoQop(t *testing.T) {
	// RFC 2069 legacy (no qop): response = MD5(HA1:nonce:HA2), no qop/nc/cnonce.
	cred := Credentials{Username: "user", Password: "pw"}
	ch := AuthChallenge{Scheme: "digest", Params: map[string]string{
		"realm": "r", "nonce": "n",
	}}
	got, err := BuildAuthorization("DESCRIBE", "rtsp://h/p", cred, ch)
	require.NoError(t, err)

	want := md5hex(md5hex("user:r:pw") + ":n:" + md5hex("DESCRIBE:rtsp://h/p"))
	assert.Equal(t, `Digest username="user", realm="r", nonce="n", uri="rtsp://h/p", `+
		`response="`+want+`", algorithm=MD5`, got)
}

func TestBuildAuthorization_Digest_RejectsSHA256(t *testing.T) {
	ch := AuthChallenge{Scheme: "digest", Params: map[string]string{
		"realm": "r", "nonce": "n", "algorithm": "SHA-256",
	}}
	_, err := BuildAuthorization("DESCRIBE", "rtsp://h/p", Credentials{Username: "u", Password: "p"}, ch)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "MD5")
}

func TestBuildAuthorization_Digest_MissingRealmNonce(t *testing.T) {
	ch := AuthChallenge{Scheme: "digest", Params: map[string]string{}}
	_, err := BuildAuthorization("DESCRIBE", "rtsp://h/p", Credentials{Username: "u", Password: "p"}, ch)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "realm or nonce")
}

package token

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
)

// Key is a public signing key a verifier trusts.
type Key struct {
	// ID is the key's RFC 7638 JWK thumbprint, the kid a token carries in
	// its header.
	ID     string
	Public ed25519.PublicKey
	// Prefix is the directory, in MoQ's form ("/acme/"), every root a token
	// signed by this key may grant lies at or beneath, or at or beneath its
	// mirror under the directory of an opt-in the key holds ("/.hls/acme/",
	// "/.abr/acme/"; see OptIns). "/" leaves the key unconstrained.
	Prefix string
	// OptIns lists the opt-ins the key signs for: the key set's "optIns"
	// member, which a control plane sets as its tenant pays for an egress.
	// A key holds exactly these, every opt-in alike: none listed holds none.
	OptIns []OptIn
	// Tenant names who the key belongs to: the key set's "tenant" member,
	// which a control plane sets to the account that registered the key (an
	// organization). A full relay shares itself between tenants, so one
	// with several keys holds one share, not one a key. "" leaves the key a
	// tenant of its own.
	Tenant string
	// Pause lists what the key starts no new sessions for. Only ActionPublish
	// can be paused: a verifier then starts no session that may publish with
	// the key, and a funnel creates no track with it (ActionCreate), even one
	// that exists, for
	// example while its owner is at a limit on broadcasts. Sessions that only
	// subscribe, post or redact still start, and live sessions
	// continue.
	Pause []Action
}

// Holds reports whether root, a directory in MoQ's form, lies at or beneath
// the key's prefix or its mirror under the directory of an opt-in it holds:
// whether a token the key signed may grant beneath it. The empty root, which
// grants nothing, is every key's.
func (k Key) Holds(root string) bool {
	return root == "" || within(root, k.Prefix, k.OptIns)
}

// Pauses reports whether the key starts no new sessions for action.
func (k Key) Pauses(action Action) bool {
	return slices.Contains(k.Pause, action)
}

// SigningKey is an app's private signing key. Keep it on the app's server;
// only its public half (Public) goes to the relay.
type SigningKey struct {
	// ID is the key's RFC 7638 JWK thumbprint, set in every token's header.
	ID      string
	Private ed25519.PrivateKey
	// Prefix is the directory the relay confines this key to, in MoQ's form
	// ("/acme/", or "/" for none); Sign refuses a grant outside it.
	Prefix string
}

var errNoKeys = errors.New("token: the key set lists no keys")

// GenerateKey returns a new Ed25519 signing key, confined to prefix, a
// directory read as Directory reads it ("acme" and "/acme/" alike; "" or "/"
// for none).
func GenerateKey(prefix string) (SigningKey, error) {
	norm, err := Directory(prefix)
	if err != nil {
		return SigningKey{}, fmt.Errorf("token: prefix: %w", err)
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return SigningKey{}, fmt.Errorf("token: generate key: %w", err)
	}
	return SigningKey{ID: thumbprint(pub), Private: priv, Prefix: norm}, nil
}

// Public returns the Key a verifier trusts for k.
func (k SigningKey) Public() Key {
	return Key{ID: k.ID, Public: k.Private.Public().(ed25519.PublicKey), Prefix: k.Prefix}
}

// jwk is one Ed25519 key in JWK form (RFC 8037), plus "prefix", "tenant",
// "pause" and "optIns" members (RFC 7517 §4 lets a JWK carry members of its
// own). D is set only for a private key.
type jwk struct {
	Kty    string   `json:"kty"`
	Crv    string   `json:"crv"`
	X      string   `json:"x"`
	D      string   `json:"d,omitempty"`
	Kid    string   `json:"kid,omitempty"`
	Prefix string   `json:"prefix,omitempty"`
	Tenant string   `json:"tenant,omitempty"`
	Pause  []Action `json:"pause,omitempty"`
	OptIns []OptIn  `json:"optIns,omitempty"`
}

func (k Key) jwk() jwk {
	return jwk{Kty: "OKP", Crv: "Ed25519", X: base64.RawURLEncoding.EncodeToString(k.Public), Kid: k.ID, Prefix: k.Prefix, Tenant: k.Tenant, Pause: k.Pause, OptIns: k.OptIns}
}

// MarshalKeySet encodes keys as a JWK Set, the file a relay loads
// (LoadKeySet). A key pausing anything but ActionPublish is refused, since a
// verifier would refuse the whole set.
func MarshalKeySet(keys ...Key) ([]byte, error) {
	set := struct {
		Keys []jwk `json:"keys"`
	}{Keys: make([]jwk, 0, len(keys))}
	for i, k := range keys {
		pause, err := normalizePause(k.Pause)
		if err != nil {
			return nil, fmt.Errorf("token: key %d: %w", i, err)
		}
		optIns, err := normalizeOptIns(k.OptIns)
		if err != nil {
			return nil, fmt.Errorf("token: key %d: %w", i, err)
		}
		j := k.jwk()
		j.Pause = pause
		j.OptIns = optIns
		set.Keys = append(set.Keys, j)
	}
	return json.Marshal(set, jsontext.WithIndent("  "))
}

// normalizePause checks that pause lists only ActionPublish and returns it as
// one entry, or nil when it lists nothing, so equal pauses compare equal.
func normalizePause(pause []Action) ([]Action, error) {
	for _, a := range pause {
		if a != ActionPublish {
			return nil, fmt.Errorf("pause %q: only %q can be paused", a, ActionPublish)
		}
	}
	if len(pause) == 0 {
		return nil, nil
	}
	return []Action{ActionPublish}, nil
}

// normalizeOptIns checks that optIns names only known opt-ins and returns
// them once each, in OptIns order, or nil for none, so equal sets compare
// equal.
func normalizeOptIns(optIns []OptIn) ([]OptIn, error) {
	for _, o := range optIns {
		if o.Directory() == "" {
			return nil, fmt.Errorf("optIns %q: not one of %v", o, OptIns())
		}
	}
	var out []OptIn
	for _, o := range OptIns() {
		if slices.Contains(optIns, o) {
			out = append(out, o)
		}
	}
	return out, nil
}

// MarshalJWK encodes k as a private JWK, the file an app signs with
// (LoadSigningKey).
func (k SigningKey) MarshalJWK() ([]byte, error) {
	j := k.Public().jwk()
	j.D = base64.RawURLEncoding.EncodeToString(k.Private.Seed())
	return json.Marshal(j, jsontext.WithIndent("  "))
}

// ParseSigningKey decodes a private Ed25519 JWK. Its prefix is read as
// Directory reads it.
func ParseSigningKey(raw []byte) (SigningKey, error) {
	var j jwk
	if err := json.Unmarshal(raw, &j); err != nil {
		return SigningKey{}, fmt.Errorf("token: decode signing key: %w", err)
	}
	if j.Kty != "OKP" || j.Crv != "Ed25519" {
		return SigningKey{}, fmt.Errorf("token: signing key: want kty OKP and crv Ed25519, got %q/%q", j.Kty, j.Crv)
	}
	seed, err := base64.RawURLEncoding.DecodeString(j.D)
	if err != nil || len(seed) != ed25519.SeedSize {
		return SigningKey{}, errors.New("token: signing key: d is not a base64url Ed25519 private key")
	}
	priv := ed25519.NewKeyFromSeed(seed)
	kid := thumbprint(priv.Public().(ed25519.PublicKey))
	if j.Kid != "" && j.Kid != kid {
		return SigningKey{}, fmt.Errorf("token: signing key: kid %q is not the key's RFC 7638 thumbprint %q", j.Kid, kid)
	}
	prefix, err := Directory(j.Prefix)
	if err != nil {
		return SigningKey{}, fmt.Errorf("token: signing key: prefix: %w", err)
	}
	return SigningKey{ID: kid, Private: priv, Prefix: prefix}, nil
}

// LoadSigningKey reads a private Ed25519 JWK from path.
func LoadSigningKey(path string) (SigningKey, error) {
	raw, err := readFile(path)
	if err != nil {
		return SigningKey{}, err
	}
	return ParseSigningKey(raw)
}

// ParseKeySet decodes a JWK Set of Ed25519 public keys, by kid. A key without
// a kid gets its RFC 7638 thumbprint; a key whose kid differs from it, or that
// is listed twice, is refused. A key's "pause" may list only "publish", so a
// misspelled entry can't leave a key unpaused; a member it doesn't know is
// ignored, as JWK prescribes. Any key that can't be used is an error, not
// skipped: the set is configuration. A key's prefix is read as Directory
// reads it, so "acme" and "/acme/" name the same one.
func ParseKeySet(raw []byte) (map[string]Key, error) {
	var set struct {
		Keys []jwk `json:"keys"`
	}
	if err := json.Unmarshal(raw, &set); err != nil {
		return nil, fmt.Errorf("token: decode key set: %w", err)
	}
	if len(set.Keys) == 0 {
		return nil, errNoKeys
	}
	keys := make(map[string]Key, len(set.Keys))
	for i, k := range set.Keys {
		if k.Kty != "OKP" || k.Crv != "Ed25519" {
			return nil, fmt.Errorf("token: key %d: want kty OKP and crv Ed25519, got %q/%q", i, k.Kty, k.Crv)
		}
		if k.D != "" {
			return nil, fmt.Errorf("token: key %d: a key set holds public keys only, but this one has a private part (d)", i)
		}
		x, err := base64.RawURLEncoding.DecodeString(k.X)
		if err != nil || len(x) != ed25519.PublicKeySize {
			return nil, fmt.Errorf("token: key %d: x is not a base64url Ed25519 public key", i)
		}
		kid := thumbprint(x)
		if k.Kid != "" && k.Kid != kid {
			return nil, fmt.Errorf("token: key %d: kid %q is not the key's RFC 7638 thumbprint %q", i, k.Kid, kid)
		}
		if _, dup := keys[kid]; dup {
			// Two entries could give one key two prefixes; neither may win.
			return nil, fmt.Errorf("token: key %d: key %q is listed twice", i, kid)
		}
		prefix, err := Directory(k.Prefix)
		if err != nil {
			return nil, fmt.Errorf("token: key %d: prefix: %w", i, err)
		}
		pause, err := normalizePause(k.Pause)
		if err != nil {
			return nil, fmt.Errorf("token: key %d: %w", i, err)
		}
		optIns, err := normalizeOptIns(k.OptIns)
		if err != nil {
			return nil, fmt.Errorf("token: key %d: %w", i, err)
		}
		keys[kid] = Key{ID: kid, Public: ed25519.PublicKey(x), Prefix: prefix, Tenant: k.Tenant, Pause: pause, OptIns: optIns}
	}
	return keys, nil
}

// LoadKeySet reads a JWK Set of Ed25519 public keys from path (ParseKeySet).
func LoadKeySet(path string) (map[string]Key, error) {
	raw, err := readFile(path)
	if err != nil {
		return nil, err
	}
	return ParseKeySet(raw)
}

// readFile reads path through an os.Root on its directory, so the read can't
// leave that directory.
func readFile(path string) ([]byte, error) {
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return nil, fmt.Errorf("token: read %s: %w", path, err)
	}
	defer func() { _ = root.Close() }() // not actionable: a read-only handle
	raw, err := root.ReadFile(filepath.Base(path))
	if err != nil {
		return nil, fmt.Errorf("token: read %s: %w", path, err)
	}
	return raw, nil
}

// thumbprint is the RFC 7638 JWK thumbprint of an Ed25519 public key: SHA-256
// over the required members in lexicographic order, base64url without
// padding. It encodes x itself, so a valid but non-canonical encoding of the
// key still yields the same kid.
func thumbprint(x []byte) string {
	enc := base64.RawURLEncoding.EncodeToString(x)
	sum := sha256.Sum256([]byte(`{"crv":"Ed25519","kty":"OKP","x":"` + enc + `"}`))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

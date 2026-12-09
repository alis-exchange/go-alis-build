package authn

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// testIssuer serves a JWKS document with one RSA and one P-256 key, as the
// identity service does while it publishes both, and counts its fetches.
type testIssuer struct {
	rsaKey  *rsa.PrivateKey
	ecKey   *ecdsa.PrivateKey
	rsaKid  string
	ecKid   string
	mu      sync.Mutex // guards ecKid, which a test changes between fetches
	fetches atomic.Int32
	agent   atomic.Value
	server  *httptest.Server
}

func newTestIssuer(t *testing.T) *testIssuer {
	t.Helper()
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	is := &testIssuer{rsaKey: rsaKey, ecKey: ecKey, rsaKid: "2026-12-09", ecKid: "es256-2026-12-09"}
	is.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		is.fetches.Add(1)
		is.agent.Store(r.UserAgent())
		is.mu.Lock()
		ecKid := is.ecKid
		is.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{
			// the identity service's RSA entry carries the legacy mod/exp too
			{
				"kid": is.rsaKid, "kty": "RSA", "alg": "RS256", "use": "sig",
				"n": b64(rsaKey.N.Bytes()), "e": b64(big.NewInt(int64(rsaKey.E)).Bytes()),
				"mod": b64(rsaKey.N.Bytes()), "exp": b64(big.NewInt(int64(rsaKey.E)).Bytes()),
			},
			ecJWK(ecKid, &ecKey.PublicKey),
		}})
	}))
	t.Cleanup(is.server.Close)
	return is
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func ecJWK(kid string, pub *ecdsa.PublicKey) map[string]string {
	x, y := make([]byte, 32), make([]byte, 32)
	pub.X.FillBytes(x)
	pub.Y.FillBytes(y)
	return map[string]string{"kid": kid, "kty": "EC", "crv": "P-256", "alg": "ES256", "use": "sig", "x": b64(x), "y": b64(y)}
}

// signJWT signs claims as alg with key (an *rsa.PrivateKey or *ecdsa.PrivateKey).
func signJWT(t *testing.T, alg, kid string, key crypto.Signer, claims map[string]any) string {
	t.Helper()
	header, _ := json.Marshal(map[string]any{"alg": alg, "kid": kid, "typ": "JWT"})
	payload, _ := json.Marshal(claims)
	input := b64(header) + "." + b64(payload)
	hashed := sha256.Sum256([]byte(input))
	var sig []byte
	switch k := key.(type) {
	case *rsa.PrivateKey:
		var err error
		if sig, err = rsa.SignPKCS1v15(rand.Reader, k, crypto.SHA256, hashed[:]); err != nil {
			t.Fatal(err)
		}
	case *ecdsa.PrivateKey:
		r, s, err := ecdsa.Sign(rand.Reader, k, hashed[:])
		if err != nil {
			t.Fatal(err)
		}
		sig = make([]byte, 64)
		r.FillBytes(sig[:32])
		s.FillBytes(sig[32:])
	}
	return input + "." + b64(sig)
}

func liveClaims() map[string]any {
	return map[string]any{"exp": time.Now().Add(time.Minute).Unix(), "aud": "https://api.alisx.com"}
}

func TestValidateTokenAcceptsRS256AndES256(t *testing.T) {
	is := newTestIssuer(t)
	client := NewClient("https://identity.alisx.com")
	client.JWKSURL = is.server.URL

	for name, token := range map[string]string{
		"RS256": signJWT(t, "RS256", is.rsaKid, is.rsaKey, liveClaims()),
		"ES256": signJWT(t, "ES256", is.ecKid, is.ecKey, liveClaims()),
	} {
		if err := client.ValidateToken(token, time.Now()); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if err := client.ValidateTokenWithAudience(token, time.Now(), "https://api.alisx.com"); err != nil {
			t.Errorf("%s with audience: %v", name, err)
		}
	}
	if got := is.fetches.Load(); got != 1 {
		t.Errorf("fetched the JWKS %d times, want 1", got)
	}
	if got, _ := is.agent.Load().(string); got != UserAgent {
		t.Errorf("User-Agent %q, want %q", got, UserAgent)
	}
}

func TestValidateTokenRefusesWrongAlgorithms(t *testing.T) {
	is := newTestIssuer(t)
	client := NewClient("https://identity.alisx.com")
	client.JWKSURL = is.server.URL

	esToken := signJWT(t, "ES256", is.ecKid, is.ecKey, liveClaims())
	esParts := strings.Split(esToken, ".")
	cases := map[string]string{
		// an RS256 header naming the EC key, and the other way round
		"RS256 header, EC key":          signJWT(t, "RS256", is.ecKid, is.rsaKey, liveClaims()),
		"ES256 header, RSA key":         signJWT(t, "ES256", is.rsaKid, is.ecKey, liveClaims()),
		"alg none":                      unsignedJWT(map[string]any{"alg": "none", "kid": is.ecKid}) + ".",
		"HS256":                         unsignedJWT(map[string]any{"alg": "HS256", "kid": is.ecKid}) + "." + b64([]byte("mac")),
		"ES256 signature in DER length": esParts[0] + "." + esParts[1] + "." + b64(make([]byte, 70)),
		"ES256 signature tampered":      esParts[0] + "." + b64([]byte(`{"exp":9999999999}`)) + "." + esParts[2],
	}
	for name, token := range cases {
		if err := client.ValidateToken(token, time.Now()); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func unsignedJWT(header map[string]any) string {
	h, _ := json.Marshal(header)
	p, _ := json.Marshal(liveClaims())
	return b64(h) + "." + b64(p)
}

func TestKeySetRefetchesUnknownKidAtMostOnceAMinute(t *testing.T) {
	is := newTestIssuer(t)
	now := time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)
	ks := NewKeySet(is.server.URL)
	ks.now = func() time.Time { return now }
	ctx := context.Background()

	if _, err := ks.Key(ctx, is.ecKid); err != nil {
		t.Fatal(err)
	}
	// a kid nobody published: no second fetch within the minute
	for range 5 {
		if _, err := ks.Key(ctx, "forged"); err == nil {
			t.Fatal("found a key for a kid that was never published")
		}
	}
	if got := is.fetches.Load(); got != 1 {
		t.Fatalf("fetched %d times within a minute, want 1", got)
	}

	// the issuer adds tomorrow's key; a minute later its kid is fetched
	is.mu.Lock()
	is.ecKid = "es256-2026-12-10"
	is.mu.Unlock()
	now = now.Add(refetchAfter)
	if _, err := ks.Key(ctx, "es256-2026-12-10"); err != nil {
		t.Fatalf("new kid after a minute: %v", err)
	}
	if got := is.fetches.Load(); got != 2 {
		t.Fatalf("fetched %d times, want 2", got)
	}
	// keys already held are kept
	if _, err := ks.Key(ctx, "es256-2026-12-09"); err != nil {
		t.Fatalf("earlier key dropped: %v", err)
	}
}

func TestParseJWKSKeepsUsableKeysOnly(t *testing.T) {
	small, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatal(err)
	}
	ec, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	p384, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	big2048, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	offCurve := ecJWK("off-curve", &ec.PublicKey)
	offCurve["y"] = offCurve["x"]
	encryption := ecJWK("enc", &ec.PublicKey)
	encryption["use"] = "enc"
	doc, _ := json.Marshal(map[string]any{"keys": []any{
		// the identity service's oldest shape: no kty, alg "RSA", mod/exp
		map[string]string{"kid": "legacy", "alg": "RSA", "mod": b64(big2048.N.Bytes()), "exp": b64(big.NewInt(int64(big2048.E)).Bytes())},
		ecJWK("p256", &ec.PublicKey),
		map[string]string{"kid": "small", "kty": "RSA", "n": b64(small.N.Bytes()), "e": "AQAB"},
		map[string]string{"kid": "p384", "kty": "EC", "crv": "P-384", "x": b64(p384.X.Bytes()), "y": b64(p384.Y.Bytes())},
		offCurve,
		encryption,
		map[string]string{"kid": "okp", "kty": "OKP", "crv": "Ed25519", "x": b64(make([]byte, 32))},
	}})
	keys, err := ParseJWKS(doc)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := keys["legacy"].(*rsa.PublicKey); !ok {
		t.Error("legacy RSA entry not read")
	}
	if _, ok := keys["p256"].(*ecdsa.PublicKey); !ok {
		t.Error("P-256 entry not read")
	}
	for _, kid := range []string{"small", "p384", "off-curve", "enc", "okp"} {
		if _, ok := keys[kid]; ok {
			t.Errorf("%s was kept", kid)
		}
	}
}

// An older client stores an EC entry as an empty RSA key (it reads only n/e or
// mod/exp). That must not stop it reading the RSA keys beside it: this is what
// lets the identity service publish EC keys before it signs with them.
func TestOlderClientsStillReadRSAKeysBesideECKeys(t *testing.T) {
	is := newTestIssuer(t)
	resp, err := http.Get(is.server.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var doc struct {
		Keys []struct {
			Kid, Mod, N, Exp, E string
		} `json:"keys"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&doc); err != nil {
		t.Fatalf("an older client could not decode the document: %v", err)
	}
	var rsaKeys int
	for _, k := range doc.Keys {
		if k.N != "" || k.Mod != "" {
			rsaKeys++
		}
	}
	if rsaKeys != 1 || len(doc.Keys) != 2 {
		t.Fatalf("got %d keys, %d with a modulus", len(doc.Keys), rsaKeys)
	}
}

package authn

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"
)

// UserAgent is the User-Agent a KeySet sends when it fetches a JWKS document.
// The identity service counts fetches by it, to see which verifiers still
// read RSA keys only.
const UserAgent = "go.alis.build/iam/v3/authn (RS256 ES256)"

const (
	// refetchAfter is how soon a KeySet fetches its document again for a
	// kid it does not know, after a fetch that worked.
	refetchAfter = time.Minute
	// retryAfter is how soon it tries again after a fetch that failed.
	retryAfter = 5 * time.Second
	// maxJWKSBytes bounds the document a KeySet reads.
	maxJWKSBytes = 1 << 20
)

// KeySet holds an issuer's public signing keys, read from its JWKS document,
// and verifies JWT signatures against them. It knows RS256 (RSA, at least
// 2048 bits) and ES256 (ECDSA on P-256).
//
// A token whose kid it does not know makes it fetch the document again, at
// most once a minute, so keys the issuer adds are picked up whatever they are
// named. A KeySet is safe for concurrent use.
type KeySet struct {
	// URL is the JWKS document's address.
	URL string
	// HTTPClient fetches the document. Nil means a client with a 10 s timeout.
	HTTPClient *http.Client

	keys sync.Map // kid -> crypto.PublicKey

	mu      sync.Mutex // serialises fetches
	nextTry time.Time
	now     func() time.Time // for tests
}

// NewKeySet returns a KeySet for the JWKS document at jwksURL. Nothing is
// fetched until a key is needed.
func NewKeySet(jwksURL string) *KeySet {
	return &KeySet{URL: jwksURL}
}

var defaultHTTPClient = &http.Client{Timeout: 10 * time.Second}

// Store adds a key under kid, for keys known ahead and for tests. key must be
// an *rsa.PublicKey or an *ecdsa.PublicKey on P-256.
func (s *KeySet) Store(kid string, key crypto.PublicKey) {
	s.keys.Store(kid, key)
}

// Key returns the key named kid, fetching the document when kid is not known
// and the last fetch is old enough.
func (s *KeySet) Key(ctx context.Context, kid string) (crypto.PublicKey, error) {
	if key, ok := s.keys.Load(kid); ok {
		return key, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if key, ok := s.keys.Load(kid); ok {
		return key, nil // another caller fetched it while this one waited
	}
	if s.clock().Before(s.nextTry) {
		return nil, fmt.Errorf("key not found for kid: %s", kid)
	}
	if err := s.fetchLocked(ctx); err != nil {
		log.Printf("failed to get public keys: %v", err)
	}
	if key, ok := s.keys.Load(kid); ok {
		return key, nil
	}
	return nil, fmt.Errorf("key not found for kid: %s", kid)
}

// Refresh fetches the document now, unless it was fetched in the last minute
// (or attempted in the last few seconds).
func (s *KeySet) Refresh(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.clock().Before(s.nextTry) {
		return nil
	}
	return s.fetchLocked(ctx)
}

func (s *KeySet) fetchLocked(ctx context.Context) error {
	s.nextTry = s.clock().Add(retryAfter)
	keys, err := FetchJWKS(ctx, s.HTTPClient, s.URL)
	if err != nil {
		return err
	}
	for kid, key := range keys {
		s.keys.Store(kid, key)
	}
	s.nextTry = s.clock().Add(refetchAfter)
	return nil
}

func (s *KeySet) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// Verify checks the signature of a JWT (a compact JWS: header.payload.signature).
// The header's alg must be RS256 or ES256 and must match the type of the key
// its kid names. Verify reads no claims: expiry, audience and the rest are the
// caller's to check.
func (s *KeySet) Verify(ctx context.Context, token string) error {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return errors.New("invalid token format, expect {hdr}.{body}.{sig}")
	}
	headerJSON, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return fmt.Errorf("failed to decode header: %w", err)
	}
	var header struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	if err := json.Unmarshal(headerJSON, &header); err != nil {
		return fmt.Errorf("failed to unmarshal header: %w", err)
	}
	if header.Alg != "RS256" && header.Alg != "ES256" {
		return fmt.Errorf("unsupported alg %q: tokens must use RS256 or ES256", header.Alg)
	}
	if header.Kid == "" {
		return errors.New("missing kid in header")
	}
	key, err := s.Key(ctx, header.Kid)
	if err != nil {
		return err
	}
	signature, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return fmt.Errorf("failed to decode signature: %w", err)
	}
	return VerifySignature(header.Alg, key, parts[0]+"."+parts[1], signature)
}

// VerifySignature checks a JWS signature over signingInput (the encoded
// header, a dot and the encoded payload). alg is RS256, with an
// *rsa.PublicKey, or ES256, with an *ecdsa.PublicKey on P-256 and the 64-byte
// R‖S signature RFC 7518 §3.4 defines. Any other pairing is refused.
func VerifySignature(alg string, key crypto.PublicKey, signingInput string, signature []byte) error {
	hashed := sha256.Sum256([]byte(signingInput))
	switch alg {
	case "RS256":
		pub, ok := key.(*rsa.PublicKey)
		if !ok {
			return fmt.Errorf("signature verification failed: alg RS256 needs an RSA key, the kid names %T", key)
		}
		if err := rsa.VerifyPKCS1v15(pub, crypto.SHA256, hashed[:], signature); err != nil {
			return fmt.Errorf("signature verification failed: %w", err)
		}
		return nil
	case "ES256":
		pub, ok := key.(*ecdsa.PublicKey)
		if !ok || pub.Curve != elliptic.P256() {
			return fmt.Errorf("signature verification failed: alg ES256 needs a P-256 key, the kid names %T", key)
		}
		if len(signature) != 64 {
			return fmt.Errorf("signature verification failed: an ES256 signature is 64 bytes, got %d", len(signature))
		}
		r := new(big.Int).SetBytes(signature[:32])
		sig := new(big.Int).SetBytes(signature[32:])
		if !ecdsa.Verify(pub, hashed[:], r, sig) {
			return errors.New("signature verification failed: ecdsa: invalid signature")
		}
		return nil
	default:
		return fmt.Errorf("unsupported alg %q: tokens must use RS256 or ES256", alg)
	}
}

// FetchJWKS reads the JWKS document at url with ParseJWKS. A nil client means
// one with a 10 s timeout.
func FetchJWKS(ctx context.Context, client *http.Client, url string) (map[string]crypto.PublicKey, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if client == nil {
		client = defaultHTTPClient
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", UserAgent)
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s returned HTTP %d", url, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxJWKSBytes))
	if err != nil {
		return nil, err
	}
	return ParseJWKS(body)
}

// ParseJWKS reads a JWKS document (RFC 7517) into keys by kid. It reads RSA
// keys (n and e, or the identity service's older mod and exp) and EC keys on
// P-256 (crv, x and y). A key it cannot use, such as an encryption key, a
// small RSA key or another curve, is left out rather than failing the rest.
func ParseJWKS(data []byte) (map[string]crypto.PublicKey, error) {
	var doc struct {
		Keys []jwk `json:"keys"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("failed to decode public keys: %w", err)
	}
	keys := make(map[string]crypto.PublicKey, len(doc.Keys))
	for _, k := range doc.Keys {
		if k.Kid == "" || (k.Use != "" && k.Use != "sig") {
			continue
		}
		key, err := k.publicKey()
		if err != nil {
			log.Printf("skipping public key %q: %v", k.Kid, err)
			continue
		}
		keys[k.Kid] = key
	}
	return keys, nil
}

type jwk struct {
	Kid string `json:"kid"`
	Kty string `json:"kty"`
	Alg string `json:"alg"`
	Use string `json:"use"`
	// RSA
	N   string `json:"n"`
	E   string `json:"e"`
	Mod string `json:"mod"`
	Exp string `json:"exp"`
	// EC
	Crv string `json:"crv"`
	X   string `json:"x"`
	Y   string `json:"y"`
}

func (k jwk) publicKey() (crypto.PublicKey, error) {
	kty := k.Kty
	if kty == "" && (k.N != "" || k.Mod != "") {
		kty = "RSA" // the identity service's older shape had no kty
	}
	switch kty {
	case "RSA":
		if k.Alg != "" && k.Alg != "RS256" && k.Alg != "RSA" {
			return nil, fmt.Errorf("RSA key for alg %q", k.Alg)
		}
		n, e := k.N, k.E
		if n == "" {
			n = k.Mod
		}
		if e == "" {
			e = k.Exp
		}
		nBytes, err := base64.RawURLEncoding.DecodeString(n)
		if err != nil {
			return nil, fmt.Errorf("failed to decode modulus: %w", err)
		}
		eBytes, err := base64.RawURLEncoding.DecodeString(e)
		if err != nil {
			return nil, fmt.Errorf("failed to decode exponent: %w", err)
		}
		modulus := new(big.Int).SetBytes(nBytes)
		exponent := new(big.Int).SetBytes(eBytes)
		if modulus.BitLen() < 2048 {
			return nil, fmt.Errorf("RSA key of %d bits", modulus.BitLen())
		}
		if !exponent.IsInt64() || exponent.Int64() < 3 || exponent.Int64() > 1<<31-1 {
			return nil, errors.New("RSA exponent out of range")
		}
		return &rsa.PublicKey{N: modulus, E: int(exponent.Int64())}, nil
	case "EC":
		if k.Alg != "" && k.Alg != "ES256" {
			return nil, fmt.Errorf("EC key for alg %q", k.Alg)
		}
		if k.Crv != "P-256" {
			return nil, fmt.Errorf("EC key on curve %q", k.Crv)
		}
		x, err := base64.RawURLEncoding.DecodeString(k.X)
		if err != nil {
			return nil, fmt.Errorf("failed to decode x: %w", err)
		}
		y, err := base64.RawURLEncoding.DecodeString(k.Y)
		if err != nil {
			return nil, fmt.Errorf("failed to decode y: %w", err)
		}
		if len(x) != 32 || len(y) != 32 {
			return nil, fmt.Errorf("P-256 coordinates are 32 bytes, got %d and %d", len(x), len(y))
		}
		point := append(append([]byte{4}, x...), y...)
		pub, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), point)
		if err != nil {
			return nil, err // not on the curve
		}
		return pub, nil
	default:
		return nil, fmt.Errorf("key type %q", k.Kty)
	}
}

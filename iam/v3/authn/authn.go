// Package authn is used to identify requesters
package authn

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

type Client struct {
	AuthURL  string
	TokenURL string
	JWKSURL  string
	ID       string
	Secret   string

	// Set to true if you store the tokens in your database for connections to OTHER services.
	// This will skip fetching the public keys from the JWKSURL, speeding up the authentication process.
	// Do NOT set to true if the tokens are provided by the client in order to access YOUR service.
	SkipSignatureValidation bool

	keySetMu sync.Mutex
	keySet   *KeySet
}

// keys returns the KeySet for JWKSURL, made on first use (and again if
// JWKSURL changes).
func (c *Client) keys() *KeySet {
	c.keySetMu.Lock()
	defer c.keySetMu.Unlock()
	if c.keySet == nil || c.keySet.URL != c.JWKSURL {
		c.keySet = NewKeySet(c.JWKSURL)
	}
	return c.keySet
}

// NewClient creates a basic client for the authorization server with common endpoints.
// Take note of the other fields on the client, like ID and Secret that might need to be set.
func NewClient(authorizationServerBaseURL string) *Client {
	return &Client{
		AuthURL:  authorizationServerBaseURL + "/authorize",
		TokenURL: authorizationServerBaseURL + "/token",
		JWKSURL:  authorizationServerBaseURL + "/.well-known/jwks.json",
	}
}

func (c *Client) AuthorizeURL(redirectURI, state string, nonce ...string) string {
	var n string
	if len(nonce) > 0 {
		n = nonce[0]
	}
	return c.AuthorizeURLWithOptions(redirectURI, state, n)
}

// AuthorizeOption adds an OpenID Connect interaction parameter to an
// authorization request (OpenID Connect Core 1.0 §3.1.2.1). Options only add
// query parameters, so an identity provider that predates them ignores them
// (RFC 6749 §3.1) and the request behaves as before.
type AuthorizeOption func(url.Values)

// WithPrompt sets the `prompt` parameter: `login` forces a fresh sign-in,
// `select_account` asks the identity provider to show its account chooser,
// `consent` re-asks for consent. Several values are space-delimited.
func WithPrompt(values ...string) AuthorizeOption {
	return func(q url.Values) { q.Set("prompt", strings.Join(values, " ")) }
}

// WithMaxAge sets the `max_age` parameter: the identity provider must
// re-authenticate the user when their last authentication is older than
// this. Its ID token then carries an `auth_time` claim.
func WithMaxAge(d time.Duration) AuthorizeOption {
	return func(q url.Values) { q.Set("max_age", strconv.FormatInt(int64(d/time.Second), 10)) }
}

// WithLoginHint sets the `login_hint` parameter: the email the identity
// provider should pre-fill or pre-select. A hint only; it never identifies
// the user.
func WithLoginHint(hint string) AuthorizeOption {
	return func(q url.Values) { q.Set("login_hint", hint) }
}

// AuthorizeURLWithOptions builds the authorization URL like AuthorizeURL,
// then applies opts. With no options the two are identical.
//
// WithPKCE has no effect here: the verifier has to be kept for the code's
// exchange, which StartLogin does in its login cookie. Use StartLogin.
func (c *Client) AuthorizeURLWithOptions(redirectURI, state, nonce string, opts ...AuthorizeOption) string {
	values, _ := c.authorizeValues(redirectURI, state, nonce, opts...)
	return c.AuthURL + "?" + values.Encode()
}

// authorizeValues is the authorization request's query, and whether an
// option asked for PKCE (WithPKCE), whose marker it removes.
func (c *Client) authorizeValues(redirectURI, state, nonce string, opts ...AuthorizeOption) (url.Values, bool) {
	values := url.Values{}
	values.Set("redirect_uri", redirectURI)
	values.Set("state", state)
	if c.ID != "" {
		values.Set("client_id", c.ID)
	}
	if nonce != "" {
		values.Set("nonce", nonce)
	}
	for _, opt := range opts {
		opt(values)
	}
	_, pkce := values[pkceMarker]
	values.Del(pkceMarker)
	return values, pkce
}

// pkceMarker is how WithPKCE tells StartLogin to bind the sign-in: options
// only write query parameters, and this one is removed before the URL is
// built. It cannot be a real parameter's name.
const pkceMarker = "\x00pkce"

// WithPKCE binds the sign-in to the browser that starts it (RFC 7636, S256):
// StartLogin keeps a fresh verifier in its login cookie and sends its
// challenge, and CompleteLogin sends the verifier with the code, so a code
// that reaches anyone else cannot be exchanged. Only StartLogin honours it.
func WithPKCE() AuthorizeOption {
	return func(q url.Values) { q.Set(pkceMarker, "S256") }
}

// WithResource names the resource the sign-in is for (RFC 8707): the
// identity service makes it the tokens' aud. A host that signs its own
// visitors in names its own origin (https://host), so the token works there
// and nowhere else. The identity service decides which resources a sign-in
// may name.
func WithResource(resource string) AuthorizeOption {
	return func(q url.Values) { q.Set("resource", resource) }
}

// ExchangeCode exchanges an authorization code for access and refresh tokens
func (c *Client) ExchangeCode(redirectURI, code string) (*Tokens, error) {
	return c.postToken(&tokenRequest{GrantType: string(authorizationCode), Code: code, RedirectURI: redirectURI})
}

// ExchangeCodeWithVerifier is ExchangeCode for a sign-in started with PKCE:
// it sends the verifier whose challenge the authorization request carried.
func (c *Client) ExchangeCodeWithVerifier(redirectURI, code, verifier string) (*Tokens, error) {
	return c.postToken(&tokenRequest{GrantType: string(authorizationCode), Code: code, RedirectURI: redirectURI, CodeVerifier: verifier})
}

// ExchangeRefreshToken trades a refresh token for another sign-in (RFC 8693
// token exchange, a refresh token for a refresh token). Which trades the
// identity service makes is its own: a workstation's shell trades the
// browser's sign-in, bound to the workstation, once, for its machine's own.
// The answer carries the new sign-in's refresh token and a first access
// token for it.
func (c *Client) ExchangeRefreshToken(subject string) (*Tokens, error) {
	return c.postToken(&tokenRequest{
		GrantType:          tokenExchange,
		SubjectToken:       subject,
		SubjectTokenType:   refreshTokenType,
		RequestedTokenType: refreshTokenType,
	})
}

const (
	tokenExchange    = "urn:ietf:params:oauth:grant-type:token-exchange"
	refreshTokenType = "urn:ietf:params:oauth:token-type:refresh_token"
)

func (c *Client) Refresh(tokens *Tokens) error {
	newTokens, err := c.postToken(&tokenRequest{GrantType: string(refreshToken), RefreshToken: tokens.RefreshToken})
	if err != nil {
		return err
	}
	tokens.AccessToken = newTokens.AccessToken
	tokens.RefreshToken = newTokens.RefreshToken
	return nil
}

type grantType string

const (
	refreshToken      grantType = "refresh_token"
	authorizationCode grantType = "authorization_code"
)

type Tokens struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	IDToken      string `json:"id_token,omitempty"`
}

// tokenRequest is a token endpoint request. The client's own id and secret
// are added by postToken.
type tokenRequest struct {
	GrantType          string `json:"grant_type"`
	ClientID           string `json:"client_id"`
	ClientSecret       string `json:"client_secret"`
	Code               string `json:"code,omitempty"`
	RedirectURI        string `json:"redirect_uri"`
	RefreshToken       string `json:"refresh_token,omitempty"`
	CodeVerifier       string `json:"code_verifier,omitempty"`
	SubjectToken       string `json:"subject_token,omitempty"`
	SubjectTokenType   string `json:"subject_token_type,omitempty"`
	RequestedTokenType string `json:"requested_token_type,omitempty"`
}

func (c *Client) postToken(body *tokenRequest) (*Tokens, error) {
	body.ClientID, body.ClientSecret = c.ID, c.Secret
	bytesBuffer := bytes.NewBuffer(nil)
	jsonEncoder := json.NewEncoder(bytesBuffer)
	if err := jsonEncoder.Encode(body); err != nil {
		return nil, fmt.Errorf("encoding body: %w", err)
	}

	// make request
	req, err := http.NewRequest(http.MethodPost, c.TokenURL, bytesBuffer)
	if err != nil {
		return nil, fmt.Errorf("creating request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("sending request: %w", err)
	}

	// handle error response
	if resp.StatusCode != 200 {
		bodyBytes, err := io.ReadAll(resp.Body)
		if err != nil {
			return nil, fmt.Errorf("reading response body: %w", err)
		}
		return nil, fmt.Errorf("%d: %s", resp.StatusCode, bodyBytes)
	}

	// handle success response
	defer resp.Body.Close()
	tokens := &Tokens{}
	if err := json.NewDecoder(resp.Body).Decode(tokens); err != nil {
		return nil, fmt.Errorf("decoding response: %w", err)
	}
	return tokens, nil
}

// Authenticate refreshes the user's access token if its invalid/expired and returns true if it was refreshed.
func (c *Client) Authenticate(tokens *Tokens, now time.Time) (bool, error) {
	if err := c.ValidateToken(tokens.AccessToken, now); err != nil {
		if tokens.RefreshToken == "" {
			return false, err
		}
		if err := c.Refresh(tokens); err != nil {
			return false, err
		}
		return true, nil
	}

	// no refresh needed
	return false, nil
}

// ValidateToken validates the token and returns an error if it is invalid.
func (c *Client) ValidateToken(token string, now time.Time) error {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return errors.New("invalid token format, expect {hdr}.{body}.{sig}")
	}

	if !c.SkipSignatureValidation {
		if err := c.keys().Verify(context.Background(), token); err != nil {
			return err
		}
	}

	// decode payload
	payload, err := decodeJWTPayload(token)
	if err != nil {
		return fmt.Errorf("failed to decode payload: %w", err)
	}

	// unmarshal payload into Jwt struct
	type Jwt struct {
		Exp int64 `json:"exp"`
	}
	var jwt Jwt
	if err := json.Unmarshal(payload, &jwt); err != nil {
		return fmt.Errorf("failed to unmarshal payload: %w", err)
	}

	// ensure payload has not expired
	if jwt.Exp < now.Unix() {
		return errors.New("token has expired")
	}

	return nil
}

// AuthenticateWithAudience refreshes the user's access token if its invalid/expired and returns true if it was refreshed.
func (c *Client) AuthenticateWithAudience(tokens *Tokens, now time.Time, audience string) (bool, error) {
	if err := c.ValidateTokenWithAudience(tokens.AccessToken, now, audience); err != nil {
		if tokens.RefreshToken == "" {
			return false, err
		}
		if err := c.Refresh(tokens); err != nil {
			return false, err
		}
		return true, nil
	}

	// no refresh needed
	return false, nil
}

// ValidateTokenWithAudience validates the token and its audience and returns an error if it is invalid.
// A token with no audience is taken for any: see ValidateTokenWithExactAudience.
func (c *Client) ValidateTokenWithAudience(token string, now time.Time, audience string) error {
	return c.validateTokenAudience(token, now, audience, false)
}

// ValidateTokenWithExactAudience is ValidateTokenWithAudience that also
// refuses a token with no audience. Such a token is a platform sign-in, good
// at every service that takes one; a host that has its visitors sign in for
// itself (WithResource) takes only the tokens made for it.
func (c *Client) ValidateTokenWithExactAudience(token string, now time.Time, audience string) error {
	return c.validateTokenAudience(token, now, audience, true)
}

// AuthenticateWithExactAudience is AuthenticateWithAudience with the exact
// check of ValidateTokenWithExactAudience.
func (c *Client) AuthenticateWithExactAudience(tokens *Tokens, now time.Time, audience string) (bool, error) {
	if err := c.ValidateTokenWithExactAudience(tokens.AccessToken, now, audience); err != nil {
		if tokens.RefreshToken == "" {
			return false, err
		}
		if err := c.Refresh(tokens); err != nil {
			return false, err
		}
		// A refresh token of another sign-in makes a token for another
		// audience: it is no more this host's than the one it replaced.
		if err := c.ValidateTokenWithExactAudience(tokens.AccessToken, now, audience); err != nil {
			return false, err
		}
		return true, nil
	}
	return false, nil
}

func (c *Client) validateTokenAudience(token string, now time.Time, audience string, exact bool) error {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return errors.New("invalid token format, expect {hdr}.{body}.{sig}")
	}

	if !c.SkipSignatureValidation {
		if err := c.keys().Verify(context.Background(), token); err != nil {
			return err
		}
	}

	// decode payload
	payload, err := decodeJWTPayload(token)
	if err != nil {
		return fmt.Errorf("failed to decode payload: %w", err)
	}

	// unmarshal payload into Jwt struct
	type Jwt struct {
		Exp int64  `json:"exp"`
		Aud string `json:"aud"`
	}
	var jwt Jwt
	if err := json.Unmarshal(payload, &jwt); err != nil {
		return fmt.Errorf("failed to unmarshal payload: %w", err)
	}

	// ensure payload has not expired
	if jwt.Exp < now.Unix() {
		return errors.New("token has expired")
	}

	// validate audience if populated, or always when exact
	if jwt.Aud == "" && exact {
		return errors.New("missing audience")
	}
	if jwt.Aud != "" && jwt.Aud != audience {
		return errors.New("invalid audience")
	}

	return nil
}

// ValidateIDTokenNonce validates the ID token and checks that it contains the expected nonce.
func (c *Client) ValidateIDTokenNonce(idToken, nonce string, now time.Time) error {
	if idToken == "" {
		return errors.New("missing id_token")
	}
	if nonce == "" {
		return errors.New("missing nonce")
	}

	payload, err := decodeJWTPayload(idToken)
	if err != nil {
		return fmt.Errorf("failed to decode payload: %w", err)
	}
	type idTokenClaims struct {
		Nonce string `json:"nonce"`
	}
	var claims idTokenClaims
	if err := json.Unmarshal(payload, &claims); err != nil {
		return fmt.Errorf("failed to unmarshal payload: %w", err)
	}
	if claims.Nonce == "" {
		return errors.New("missing nonce claim")
	}
	if subtle.ConstantTimeCompare([]byte(claims.Nonce), []byte(nonce)) != 1 {
		return errors.New("nonce mismatch")
	}
	return nil
}

func decodeJWTPayload(token string) ([]byte, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, errors.New("invalid token format, expect {hdr}.{body}.{sig}")
	}
	return base64.RawURLEncoding.DecodeString(parts[1])
}

// SyncPublicKeys fetches the identity service's public keys, unless they were
// fetched in the last minute. Calling it is optional: a token whose key is not
// known yet makes the client fetch them.
func (c *Client) SyncPublicKeys(now time.Time) {
	if err := c.keys().Refresh(context.Background()); err != nil {
		log.Printf("failed to get public keys: %v", err)
	}
}

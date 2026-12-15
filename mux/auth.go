package mux

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.alis.build/alog"
	"go.alis.build/iam/v3"
	"go.alis.build/iam/v3/authn"
)

const (
	// AuthCallbackPath is the route path registered for OAuth callback handling.
	//
	// The package registers a GET handler for this path during init.
	AuthCallbackPath string = "/auth/callback"

	// LogoutPath is the route path registered for clearing authentication cookies.
	//
	// The package registers a GET handler for this path during init.
	LogoutPath string = "/auth/logout"

	// SwitchAccountPath is the route path registered for switching accounts:
	// it clears this service's authentication cookies and starts a new login
	// that asks the identity provider to show its account chooser
	// (prompt=select_account), returning to the relative path in the
	// `return_to` query parameter (or "/"). An identity provider without an
	// account chooser simply shows its normal sign-in page.
	//
	// The package registers a GET handler for this path during init.
	SwitchAccountPath string = "/auth/switch"
)

var (
	// PostAuthRedirectCookie is the cookie name reserved for post-login redirects.
	//
	// Callers may change this value before handling requests if they need to
	// align cookie names across services.
	PostAuthRedirectCookie string = "post_auth_redirect_uri"

	// AccessTokenCookie is the cookie name used to store the IAM access token.
	//
	// Callers may change this value before handling requests if their service
	// uses a different cookie naming convention.
	AccessTokenCookie string = "access_token"

	// RefreshTokenCookie is the cookie name used to store the IAM refresh token.
	//
	// Callers may change this value before handling requests if their service
	// uses a different cookie naming convention.
	RefreshTokenCookie string = "refresh_token"

	// AuthCookiesDomain is the Domain attribute applied to authentication cookies.
	//
	// The default empty string leaves the cookie host-only. Set this before
	// serving requests when cookies should be shared across subdomains.
	AuthCookiesDomain string = ""

	// AcceptedAudiences lists the aud claim values this service accepts in IAM
	// access tokens.
	//
	// When empty, which is the default, a populated aud claim must equal
	// RequestHost(r) for the request being served. That is the historical
	// behaviour. It compares against the client-controlled Host header, and it
	// forces an identity provider to omit aud entirely, because a token minted
	// for one service is rejected by every other host.
	//
	// When set, a populated aud must contain one of these values, compared
	// exactly, and RequestHost is no longer consulted. Both a string aud and an
	// RFC 7519 array of strings are accepted, and an array matches when any of
	// its elements does. A token carrying no aud is still accepted and reported
	// through MissingAudienceHandler. A token whose aud does not match is never
	// refreshed, and a refreshed token is checked in turn.
	//
	// Set this before serving requests. Migration order matters: every resource
	// server has to be running a mux that accepts the audience before the
	// identity provider starts populating aud, because earlier versions reject
	// any aud other than their own origin.
	AcceptedAudiences []string

	// MissingAudienceHandler is called when AcceptedAudiences is set and the
	// authenticated access token carries no aud claim.
	//
	// The default logs and accepts the request, which holds the deprecation
	// window open while the identity provider is migrated to populating aud. The
	// log line is the signal for timing that cutover: it shows which services
	// have adopted AcceptedAudiences, and later whether any token without an
	// audience is still in circulation. Return an error, such as
	// UnauthorizedErr("missing audience"), to close the window. The error is
	// returned to the client as-is and never starts a login redirect.
	//
	// It is never called while AcceptedAudiences is empty.
	MissingAudienceHandler = func(w http.ResponseWriter, r *http.Request) error {
		alog.Infof(r.Context(), "access token accepted without aud claim: %s %s", r.Method, r.URL.Path)
		return nil
	}

	// AuthClient is the authentication client used by the built-in auth handlers.
	//
	// It is initialized from IDENTITY_SERVICE_URL during package init, and stays
	// nil when that variable is unset: a service that registers no
	// Authenticated* route (a gRPC-only service, say) never needs it. Tests or
	// services with custom authentication plumbing may replace it before
	// registering authenticated routes.
	AuthClient *authn.Client

	// LoginOptions, when set, returns the OpenID Connect interaction options
	// (authn.WithPrompt, authn.WithMaxAge, authn.WithLoginHint, and
	// authn.WithPKCE and authn.WithResource for a bound sign-in) the login
	// redirect for an unauthenticated browser navigation, and the account
	// switch, carry. Nil, the
	// default, leaves the redirect exactly as before; identity providers that
	// predate the parameters ignore them.
	LoginOptions func(r *http.Request) []authn.AuthorizeOption

	// SignedIn, when set, is called at the sign-in callback once the code is
	// exchanged and before the auth cookies are set, with the tokens they
	// will hold. An error ends the sign-in: no cookies are set and the error
	// is answered. A workstation's shell trades the browser's bound sign-in
	// for its machine's own here (authn.Client.ExchangeRefreshToken), before
	// the browser holds the cookie. Nil, the default, changes nothing.
	SignedIn func(w http.ResponseWriter, r *http.Request, tokens *authn.Tokens) error

	// What to do for unauthorized requests. By default this just returns a 401 status.
	UnauthorizedHandler = func(w http.ResponseWriter, r *http.Request, details string) error {
		return UnauthorizedErr("%s", details)
	}

	PostAuthMiddleware Middleware = func(w http.ResponseWriter, r *http.Request, handler Func) error {
		return handler(w, r)
	}
)

func init() {
	if identityServiceURL := os.Getenv(identityServiceURLEnv); identityServiceURL != "" {
		AuthClient = authn.NewClient(identityServiceURL)
	}
	Get(AuthCallbackPath, requireAuthClient(callbackHandle))
	Get(LogoutPath, logoutHandle)
	Get(SwitchAccountPath, requireAuthClient(switchAccountHandle))
}

// identityServiceURLEnv names the variable AuthClient is built from.
const identityServiceURLEnv = "IDENTITY_SERVICE_URL"

// errNoAuthClient explains a nil AuthClient: the variable it is built from
// was not set when the package was initialised.
func errNoAuthClient(route string) string {
	return identityServiceURLEnv + " is not set, and " + route + " needs it to sign people in: set it to the identity service's origin (for example https://users-v1-<project-number>.<region>.run.app)"
}

// requireAuthClient wraps a built-in auth handler so a service started
// without IDENTITY_SERVICE_URL answers with the reason instead of a nil
// dereference.
func requireAuthClient(handler Func) Func {
	return func(w http.ResponseWriter, r *http.Request) error {
		if AuthClient == nil {
			return InternalServerErr("%s", errNoAuthClient(r.URL.Path))
		}
		return handler(w, r)
	}
}

// authMiddleware authenticates a request before invoking handler.
//
// It reads tokens from the configured auth cookies, falls back to the bearer
// Authorization header for the access token, and refreshes auth cookies when the
// authentication client rotates tokens. When authentication fails, browser page
// navigations are redirected to the identity service authorization URL with the
// original path and query as state. Non-navigation requests, including API calls
// from browsers, receive a 401 Unauthorized error instead of a redirect.
func authMiddleware(w http.ResponseWriter, r *http.Request, handler Func) error {
	tokens, refreshed, err := authenticateRequest(r)
	if err != nil {
		if !IsBrowserNavigationRequest(r) {
			return UnauthorizedHandler(w, r, err.Error())
		}
		fullPath := r.URL.Path
		if r.URL.RawQuery != "" {
			fullPath += "?" + r.URL.RawQuery
		}
		callbackURI := RequestHost(r) + AuthCallbackPath
		var opts []authn.AuthorizeOption
		if LoginOptions != nil {
			opts = LoginOptions(r)
		}
		login, err := AuthClient.StartLogin(w, r, callbackURI, fullPath, opts...)
		if err != nil {
			return InternalServerErr("Failed to start login: %s", err.Error())
		}
		http.Redirect(w, r, login.URL, http.StatusTemporaryRedirect)
		return nil
	}

	// save refreshed tokens if any
	if refreshed {
		setAuthCookie(w, r, AccessTokenCookie, tokens.AccessToken, 400*24*3600)
		setAuthCookie(w, r, RefreshTokenCookie, tokens.RefreshToken, 400*24*3600)
	}

	// enforce the configured audiences against the token this request uses,
	// which is the refreshed one if a refresh happened
	if len(AcceptedAudiences) > 0 {
		if err := checkAudience(w, r, tokens.AccessToken); err != nil {
			return err
		}
	}

	// set identity in context
	identity := iam.MustFromJWT(tokens.AccessToken)
	r = r.WithContext(identity.Context(r.Context()))
	return PostAuthMiddleware(w, r, handler)
}

// authenticateRequest finds the tokens a request runs on, refreshing them
// when the access token has expired.
//
// Tokens come from the AccessTokenCookie and RefreshTokenCookie cookies, and
// the access token from a bearer Authorization header when no access cookie
// is sent. A browser can send several cookies with the same name: an older
// identity service (the platform-managed IdP of go.alis.build/iam v1, for
// one) may have left its own access_token and refresh_token on a parent
// domain, and those come first in the Cookie header. Reading only the first
// would fail on the stale cookie every time and send the browser round the
// login loop for good, since the callback's fresh cookies never replace one
// on another domain. So each access token is tried without refreshing, then
// each refresh token in turn: a stale cookie never hides a good one, and a
// good refresh token is presented to the identity service once.
//
// With one cookie of each name, which is the usual case, this is a single
// authentication exactly as before.
func authenticateRequest(r *http.Request) (*authn.Tokens, bool, error) {
	accessTokens := cookieValues(r, AccessTokenCookie)
	if len(accessTokens) == 0 {
		if bearer := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "); bearer != "" {
			accessTokens = []string{bearer}
		}
	}
	refreshTokens := cookieValues(r, RefreshTokenCookie)

	authenticate := func(tokens *authn.Tokens) (bool, error) {
		if len(AcceptedAudiences) == 0 {
			return AuthClient.AuthenticateWithAudience(tokens, time.Now(), RequestHost(r))
		}
		// The audience is enforced by checkAudience after this, against the
		// token the request ends up using. Leaving it out here keeps a token
		// with the wrong audience from being refreshed into an accepted one.
		return AuthClient.Authenticate(tokens, time.Now())
	}

	if len(accessTokens) <= 1 && len(refreshTokens) <= 1 {
		tokens := &authn.Tokens{}
		if len(accessTokens) == 1 {
			tokens.AccessToken = accessTokens[0]
		}
		if len(refreshTokens) == 1 {
			tokens.RefreshToken = refreshTokens[0]
		}
		refreshed, err := authenticate(tokens)
		return tokens, refreshed, err
	}

	var firstErr error
	for _, accessToken := range accessTokens {
		tokens := &authn.Tokens{AccessToken: accessToken}
		if _, err := authenticate(tokens); err == nil {
			return tokens, false, nil
		} else if firstErr == nil {
			firstErr = err
		}
	}
	for _, refreshToken := range refreshTokens {
		tokens := &authn.Tokens{RefreshToken: refreshToken}
		refreshed, err := authenticate(tokens)
		if err == nil {
			return tokens, refreshed, nil
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	return nil, false, firstErr
}

// cookieValues returns the non-empty values of every cookie named name, in
// the order the browser sent them.
func cookieValues(r *http.Request, name string) []string {
	var values []string
	for _, cookie := range r.CookiesNamed(name) {
		if cookie.Value != "" {
			values = append(values, cookie.Value)
		}
	}
	return values
}

// checkAudience enforces AcceptedAudiences against the aud claim of token.
//
// A mismatch is rejected through UnauthorizedHandler for every kind of request,
// browser navigations included. Logging in again cannot repair a mismatch,
// because the identity provider would mint another token with the same
// audience, so redirecting would bounce the browser between the two services
// indefinitely. A token with no aud claim is left to MissingAudienceHandler.
func checkAudience(w http.ResponseWriter, r *http.Request, token string) error {
	audiences, err := jwtAudiences(token)
	if err != nil {
		return UnauthorizedHandler(w, r, err.Error())
	}
	if len(audiences) == 0 {
		return MissingAudienceHandler(w, r)
	}
	for _, audience := range audiences {
		if slices.Contains(AcceptedAudiences, audience) {
			return nil
		}
	}
	return UnauthorizedHandler(w, r, fmt.Sprintf("invalid audience %q", audiences))
}

// jwtAudiences returns the aud claim of token.
//
// RFC 7519 allows aud to be a single string or an array of strings, and both
// are returned as a slice. A token with no aud claim, or an empty one, returns
// nil without an error so the caller can treat it as absent. Any other shape is
// an error, so an audience that cannot be read is rejected rather than ignored.
// The signature is not checked here; the token must be validated first.
func jwtAudiences(token string) ([]string, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, errors.New("invalid token format, expect {hdr}.{body}.{sig}")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, fmt.Errorf("failed to decode payload: %w", err)
	}
	var claims struct {
		Aud json.RawMessage `json:"aud"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		return nil, fmt.Errorf("failed to unmarshal payload: %w", err)
	}
	if len(claims.Aud) == 0 {
		return nil, nil
	}
	// A JSON null unmarshals into the string form without error and leaves it
	// empty, so it is treated as absent alongside "".
	var single string
	if err := json.Unmarshal(claims.Aud, &single); err == nil {
		if single == "" {
			return nil, nil
		}
		return []string{single}, nil
	}
	var many []string
	if err := json.Unmarshal(claims.Aud, &many); err != nil {
		return nil, fmt.Errorf("invalid aud claim: %w", err)
	}
	if len(many) == 0 {
		return nil, nil
	}
	return many, nil
}

func callbackHandle(w http.ResponseWriter, r *http.Request) error {
	callbackURI := RequestHost(r) + AuthCallbackPath
	tokens, returnTo, err := AuthClient.CompleteLogin(w, r, callbackURI)
	if err != nil {
		return BadRequestErr("Failed to complete login: %s", err.Error())
	}
	if SignedIn != nil {
		if err := SignedIn(w, r, tokens); err != nil {
			return err
		}
	}
	setAuthCookie(w, r, AccessTokenCookie, tokens.AccessToken, 400*24*3600)
	setAuthCookie(w, r, RefreshTokenCookie, tokens.RefreshToken, 400*24*3600)

	// redirect to post auth redirect uri
	http.Redirect(w, r, returnTo, http.StatusTemporaryRedirect)
	return nil
}

func logoutHandle(w http.ResponseWriter, r *http.Request) error {
	ClearAuthCookies(w)
	http.Redirect(w, r, "/", http.StatusTemporaryRedirect)
	return nil
}

// switchAccountHandle clears the auth cookies and starts a login that asks
// for the identity provider's account chooser. return_to is honoured only as
// a relative path, so the parameter can never turn this into an open
// redirect.
func switchAccountHandle(w http.ResponseWriter, r *http.Request) error {
	ClearAuthCookies(w)
	returnTo := r.URL.Query().Get("return_to")
	if !strings.HasPrefix(returnTo, "/") || strings.HasPrefix(returnTo, "//") {
		returnTo = "/"
	}
	callbackURI := RequestHost(r) + AuthCallbackPath
	// The service's own options first (a bound sign-in's PKCE and resource
	// among them), then the account chooser.
	var opts []authn.AuthorizeOption
	if LoginOptions != nil {
		opts = LoginOptions(r)
	}
	opts = append(opts, authn.WithPrompt("select_account"))
	login, err := AuthClient.StartLogin(w, r, callbackURI, returnTo, opts...)
	if err != nil {
		return InternalServerErr("Failed to start login: %s", err.Error())
	}
	http.Redirect(w, r, login.URL, http.StatusSeeOther)
	return nil
}

// ClearAuthCookies expires the access and refresh token cookies.
//
// It uses the currently configured AccessTokenCookie, RefreshTokenCookie, and
// AuthCookiesDomain values. The default logout handler calls this function, and
// custom handlers can call it when they need to terminate a browser session.
func ClearAuthCookies(w http.ResponseWriter) {
	setAuthCookie(w, nil, AccessTokenCookie, "", -1)
	setAuthCookie(w, nil, RefreshTokenCookie, "", -1)
}

func setAuthCookie(w http.ResponseWriter, r *http.Request, name, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name:     name,
		Value:    value,
		Domain:   AuthCookiesDomain,
		Path:     "/",
		HttpOnly: true,
		Secure:   shouldSecureAuthCookies(r),
		MaxAge:   maxAge,
		SameSite: http.SameSiteLaxMode,
	})
}

func shouldSecureAuthCookies(r *http.Request) bool {
	// Cookie Secure must match the scheme the browser is using for this app.
	// Local development commonly runs on plain http://localhost, and browsers
	// will not store Secure cookies set by an HTTP response. If we mark those
	// callback cookies as Secure, the callback succeeds, redirects to the app,
	// and the next request starts a fresh login because no auth cookies were
	// persisted.
	if r == nil {
		// Callers such as ClearAuthCookies do not have the request available.
		// Default to secure in that case so cookie writes without request context
		// preserve the safest production behavior.
		return true
	}

	// RequestHost centralizes the scheme decision for TLS, Cloud Run, ngrok, and
	// local HTTP. Reusing it keeps the cookie policy aligned with the callback
	// URL we send to the identity service for the same request.
	return strings.HasPrefix(RequestHost(r), "https://")
}

// AuthenticatedHandle registers an authenticated route on the package-level mux.
//
// The auth middleware runs before any middlewares supplied by the caller. It
// authenticates access and refresh tokens from cookies, falls back to a bearer
// Authorization header for the access token, refreshes cookies when needed, and
// stores the IAM identity in the request context before invoking handleFunc.
//
// When AcceptedAudiences is set, the aud claim of the token the request ends up
// using is checked after any refresh. See AcceptedAudiences and
// MissingAudienceHandler.
//
// If authentication fails for a browser navigation request, the middleware
// redirects the user to the identity service authorization URL. The redirect uses
// RequestHost plus AuthCallbackPath as the OAuth callback URI and preserves the
// requested path and query in the authorization state so the callback can return
// the browser to the originally requested page. Requests that do not look like
// top-level browser navigations receive UnauthorizedErr instead, which avoids
// converting API calls into HTML login redirects.
func AuthenticatedHandle(pattern string, handleFunc Func, middlewares ...Middleware) {
	if AuthClient == nil {
		panic(errNoAuthClient("the authenticated route " + strconv.Quote(pattern)))
	}
	Handle(pattern, handleFunc, append(
		[]Middleware{authMiddleware}, middlewares...,
	)...)
}

// AuthenticatedHandleHTTP registers an authenticated http.Handler on the package-level mux.
//
// It adapts httpHandler into a Func and applies the same auth middleware used by
// AuthenticatedHandle before running any caller-supplied middlewares. Use this
// for generated REST gateways, nested ServeMux values, or other standard
// http.Handler implementations that should use the browser/session
// authentication flow.
func AuthenticatedHandleHTTP(pattern string, httpHandler http.Handler, middlewares ...Middleware) {
	AuthenticatedHandle(pattern, func(w http.ResponseWriter, r *http.Request) error {
		httpHandler.ServeHTTP(w, r)
		return nil
	}, middlewares...)
}

// AuthenticatedHandleGRPCWeb registers an authenticated gRPC-Web handler.
//
// POST requests are authenticated with the same browser/session auth middleware
// used by AuthenticatedHandle and are served only when they look like gRPC-Web
// requests. OPTIONS preflight requests are not authenticated, because browsers
// must receive the gRPC-Web adapter's CORS preflight response before sending the
// authenticated POST request.
func AuthenticatedHandleGRPCWeb(grpcWebHandler http.Handler, middlewares ...Middleware) {
	AuthenticatedHandle("POST /", func(w http.ResponseWriter, r *http.Request) error {
		if !IsGRPCWebRequest(r) {
			return NotFoundErr("request did not match a REST route or gRPC-Web request")
		}
		grpcWebHandler.ServeHTTP(w, r)
		return nil
	}, middlewares...)
	Handle("OPTIONS /", func(w http.ResponseWriter, r *http.Request) error {
		if !IsGRPCWebRequest(r) {
			return NotFoundErr("request did not match a REST route or gRPC-Web preflight request")
		}
		grpcWebHandler.ServeHTTP(w, r)
		return nil
	}, middlewares...)
}

// AuthenticatedOptions registers an authenticated OPTIONS route for pattern.
//
// It is equivalent to calling AuthenticatedHandle with "OPTIONS " prefixed to
// pattern.
func AuthenticatedOptions(pattern string, handleFunc Func, middlewares ...Middleware) {
	AuthenticatedHandle("OPTIONS "+pattern, handleFunc, middlewares...)
}

// AuthenticatedGet registers an authenticated GET route for pattern.
//
// It is equivalent to calling AuthenticatedHandle with "GET " prefixed to
// pattern.
func AuthenticatedGet(pattern string, handleFunc Func, middlewares ...Middleware) {
	AuthenticatedHandle("GET "+pattern, handleFunc, middlewares...)
}

// AuthenticatedPost registers an authenticated POST route for pattern.
//
// It is equivalent to calling AuthenticatedHandle with "POST " prefixed to
// pattern.
func AuthenticatedPost(pattern string, handleFunc Func, middlewares ...Middleware) {
	AuthenticatedHandle("POST "+pattern, handleFunc, middlewares...)
}

// AuthenticatedPatch registers an authenticated PATCH route for pattern.
//
// It is equivalent to calling AuthenticatedHandle with "PATCH " prefixed to
// pattern.
func AuthenticatedPatch(pattern string, handleFunc Func, middlewares ...Middleware) {
	AuthenticatedHandle("PATCH "+pattern, handleFunc, middlewares...)
}

// AuthenticatedPut registers an authenticated PUT route for pattern.
//
// It is equivalent to calling AuthenticatedHandle with "PUT " prefixed to
// pattern.
func AuthenticatedPut(pattern string, handleFunc Func, middlewares ...Middleware) {
	AuthenticatedHandle("PUT "+pattern, handleFunc, middlewares...)
}

// AuthenticatedDelete registers an authenticated DELETE route for pattern.
//
// It is equivalent to calling AuthenticatedHandle with "DELETE " prefixed to
// pattern.
func AuthenticatedDelete(pattern string, handleFunc Func, middlewares ...Middleware) {
	AuthenticatedHandle("DELETE "+pattern, handleFunc, middlewares...)
}

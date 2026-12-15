package authn

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"
)

// A sign-in started WithPKCE and WithResource sends an S256 challenge and the
// resource, keeps the verifier in the HttpOnly login cookie, and CompleteLogin
// sends that verifier with the code.
func TestStartLoginWithPKCEAndResource(t *testing.T) {
	var tokenRequest tokenRequest
	tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&tokenRequest); err != nil {
			t.Fatal(err)
		}
		_ = json.NewEncoder(w).Encode(&Tokens{AccessToken: "a", RefreshToken: "r"})
	}))
	defer tokenServer.Close()
	client := NewClient("https://identity.alisx.com")
	client.TokenURL = tokenServer.URL

	const origin = "https://pbdwtvwqqr-ws.marvel.alis.dev"
	start := httptest.NewRecorder()
	login, err := client.StartLogin(start, httptest.NewRequest(http.MethodGet, origin+"/", nil), origin+"/auth/callback", "/", WithPKCE(), WithResource(origin))
	if err != nil {
		t.Fatal(err)
	}
	authURL, err := url.Parse(login.URL)
	if err != nil {
		t.Fatal(err)
	}
	q := authURL.Query()
	expect(t, q.Get("resource"), origin)
	expect(t, q.Get("code_challenge_method"), "S256")
	if _, leaked := q[pkceMarker]; leaked {
		t.Fatal("the PKCE marker reached the authorization URL")
	}
	cookies := start.Result().Cookies()
	transaction, err := readLoginTransactionCookie(&http.Request{Header: http.Header{"Cookie": {cookies[0].String()}}})
	if err != nil {
		t.Fatal(err)
	}
	if transaction.Verifier == "" {
		t.Fatal("no verifier kept")
	}
	expect(t, q.Get("code_challenge"), codeChallenge(transaction.Verifier))

	callback := httptest.NewRequest(http.MethodGet, origin+"/auth/callback?code=c&state="+url.QueryEscape(login.State), nil)
	callback.AddCookie(cookies[0])
	if _, _, err := client.CompleteLogin(httptest.NewRecorder(), callback, origin+"/auth/callback"); err != nil {
		t.Fatal(err)
	}
	expect(t, tokenRequest.CodeVerifier, transaction.Verifier)
	expect(t, tokenRequest.Code, "c")
}

// Without WithPKCE nothing changes: no challenge, no verifier sent.
func TestStartLoginWithoutPKCE(t *testing.T) {
	client := NewClient("https://identity.alisx.com")
	login, err := client.StartLogin(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "https://app.example.com/", nil), "https://app.example.com/auth/callback", "/")
	if err != nil {
		t.Fatal(err)
	}
	authURL, _ := url.Parse(login.URL)
	expect(t, authURL.Query().Get("code_challenge"), "")
	expect(t, authURL.Query().Get("resource"), "")
}

// AuthorizeURLWithOptions cannot keep a verifier, so WithPKCE adds nothing
// there, and its marker never reaches the URL.
func TestAuthorizeURLWithOptionsIgnoresPKCE(t *testing.T) {
	client := NewClient("https://identity.alisx.com")
	plain := client.AuthorizeURLWithOptions("https://app.example.com/auth/callback", "st", "n")
	expect(t, client.AuthorizeURLWithOptions("https://app.example.com/auth/callback", "st", "n", WithPKCE()), plain)
}

func TestExchangeRefreshToken(t *testing.T) {
	var got tokenRequest
	tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Fatal(err)
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"access_token": "a", "refresh_token": "machine", "issued_token_type": refreshTokenType})
	}))
	defer tokenServer.Close()
	client := NewClient("https://identity.alisx.com")
	client.TokenURL = tokenServer.URL
	tokens, err := client.ExchangeRefreshToken("browser")
	if err != nil {
		t.Fatal(err)
	}
	expect(t, tokens.RefreshToken, "machine")
	expect(t, got.GrantType, "urn:ietf:params:oauth:grant-type:token-exchange")
	expect(t, got.SubjectToken, "browser")
	expect(t, got.SubjectTokenType, "urn:ietf:params:oauth:token-type:refresh_token")
	expect(t, got.RequestedTokenType, "urn:ietf:params:oauth:token-type:refresh_token")
	expect(t, got.ClientID, "")
}

// The exact check refuses a token with no audience, which the plain check
// takes for any.
func TestValidateTokenWithExactAudience(t *testing.T) {
	client := NewClient("https://identity.alisx.com")
	client.SkipSignatureValidation = true
	now := time.Now()
	exp := now.Add(time.Minute).Unix()
	const host = "https://pbdwtvwqqr-ws.marvel.alis.dev"
	for _, tc := range []struct {
		name         string
		aud          any
		plain, exact bool
	}{
		{"made for this host", host, true, true},
		{"no audience", nil, true, false},
		{"empty audience", "", true, false},
		{"another host", "https://abcdefghij-ws.marvel.alis.dev", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			claims := map[string]any{"exp": exp}
			if tc.aud != nil {
				claims["aud"] = tc.aud
			}
			token := testJWT(t, claims)
			expect(t, client.ValidateTokenWithAudience(token, now, host) == nil, tc.plain)
			expect(t, client.ValidateTokenWithExactAudience(token, now, host) == nil, tc.exact)
		})
	}
}

// A refresh that answers with a token for another audience is refused: the
// cookie held a sign-in that is not this host's.
func TestAuthenticateWithExactAudienceChecksTheRefreshedToken(t *testing.T) {
	const host = "https://pbdwtvwqqr-ws.marvel.alis.dev"
	var aud string
	tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(&Tokens{AccessToken: testJWT(t, map[string]any{"exp": time.Now().Add(time.Minute).Unix(), "aud": aud}), RefreshToken: "r"})
	}))
	defer tokenServer.Close()
	client := NewClient("https://identity.alisx.com")
	client.TokenURL = tokenServer.URL
	client.SkipSignatureValidation = true
	expired := testJWT(t, map[string]any{"exp": time.Now().Add(-time.Minute).Unix(), "aud": host})

	aud = host
	refreshed, err := client.AuthenticateWithExactAudience(&Tokens{AccessToken: expired, RefreshToken: "r"}, time.Now(), host)
	if err != nil || !refreshed {
		t.Fatalf("own host: refreshed=%v err=%v", refreshed, err)
	}
	aud = ""
	if _, err := client.AuthenticateWithExactAudience(&Tokens{AccessToken: expired, RefreshToken: "r"}, time.Now(), host); err == nil {
		t.Fatal("a refresh into an unbound token was taken")
	}
}

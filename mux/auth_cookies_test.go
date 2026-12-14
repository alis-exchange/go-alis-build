package mux

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"go.alis.build/iam/v3/authn"
)

// sameNameTestEnv records the refresh tokens a same-name cookie test sent to
// the identity service, and whether the route's handler ran.
type sameNameTestEnv struct {
	mu         sync.Mutex
	refreshed  []string
	handlerRan bool
}

func (e *sameNameTestEnv) refreshes() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.refreshed...)
}

// setupSameNameTest installs a fresh mux with one authenticated route and an
// identity service whose token endpoint accepts only goodRefresh, answering
// with freshAccess. Signatures are not checked, so a token passes when it is
// well formed, unexpired and carries no other host's audience.
func setupSameNameTest(t *testing.T, goodRefresh, freshAccess string) *sameNameTestEnv {
	t.Helper()
	env := &sameNameTestEnv{}

	mux = http.NewServeMux()
	gateway = nil
	oldAuthClient, oldAccepted := AuthClient, AcceptedAudiences

	tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Error(err)
		}
		grant := r.PostForm.Get("refresh_token")
		if grant == "" {
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			grant = body["refresh_token"]
		}
		env.mu.Lock()
		env.refreshed = append(env.refreshed, grant)
		env.mu.Unlock()
		if grant != goodRefresh {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(&authn.Tokens{AccessToken: freshAccess, RefreshToken: "rotated-refresh-token"})
	}))
	AuthClient = authn.NewClient("https://identity.example.com")
	AuthClient.TokenURL = tokenServer.URL
	AuthClient.SkipSignatureValidation = true
	AcceptedAudiences = nil
	t.Cleanup(func() {
		tokenServer.Close()
		AuthClient, AcceptedAudiences = oldAuthClient, oldAccepted
	})

	AuthenticatedGet("/secure", func(w http.ResponseWriter, r *http.Request) error {
		env.mu.Lock()
		env.handlerRan = true
		env.mu.Unlock()
		return nil
	})
	return env
}

// sameNameRequest calls /secure with the cookies in the order given, the way a
// browser lists a parent-domain cookie before the host's own.
func sameNameRequest(cookies [][2]string, navigation bool) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "http://app.example.com/secure", nil)
	if navigation {
		req.Header.Set("Accept", "text/html")
	} else {
		req.Header.Set("Accept", "application/json")
	}
	for _, c := range cookies {
		req.AddCookie(&http.Cookie{Name: c[0], Value: c[1]})
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

// TestAuthMiddlewareSameNameCookies covers a browser that still carries an
// older identity service's access_token and refresh_token on a parent domain
// beside this service's own.
func TestAuthMiddlewareSameNameCookies(t *testing.T) {
	valid := time.Now().Add(time.Minute)
	expired := time.Now().Add(-time.Minute)

	t.Run("a stale access token before a good one does not block the request", func(t *testing.T) {
		env := setupSameNameTest(t, "good-refresh", "")
		rec := sameNameRequest([][2]string{
			{AccessTokenCookie, "legacy-access-token"},
			{AccessTokenCookie, audienceToken(t, valid, nil)},
			{RefreshTokenCookie, "legacy-refresh"},
			{RefreshTokenCookie, "good-refresh"},
		}, true)
		expect(t, rec.Code, http.StatusOK)
		expect(t, env.handlerRan, true)
		expect(t, len(env.refreshes()), 0)
	})

	t.Run("a stale refresh token before a good one refreshes once", func(t *testing.T) {
		fresh := audienceToken(t, valid, nil)
		env := setupSameNameTest(t, "good-refresh", fresh)
		rec := sameNameRequest([][2]string{
			{AccessTokenCookie, "legacy-access-token"},
			{AccessTokenCookie, audienceToken(t, expired, nil)},
			{RefreshTokenCookie, "legacy-refresh"},
			{RefreshTokenCookie, "good-refresh"},
		}, true)
		expect(t, rec.Code, http.StatusOK)
		expect(t, env.handlerRan, true)
		got := env.refreshes()
		expect(t, strings.Join(got, ","), "legacy-refresh,good-refresh")
		expect(t, CookieByName(rec.Result().Cookies(), AccessTokenCookie).Value, fresh)
		expect(t, CookieByName(rec.Result().Cookies(), RefreshTokenCookie).Value, "rotated-refresh-token")
	})

	t.Run("only stale cookies still start a login", func(t *testing.T) {
		env := setupSameNameTest(t, "good-refresh", "")
		rec := sameNameRequest([][2]string{
			{AccessTokenCookie, "legacy-access-token"},
			{AccessTokenCookie, audienceToken(t, expired, nil)},
			{RefreshTokenCookie, "legacy-refresh"},
			{RefreshTokenCookie, "revoked-refresh"},
		}, true)
		expect(t, rec.Code, http.StatusTemporaryRedirect)
		if !strings.HasPrefix(rec.Header().Get("Location"), "https://identity.example.com/authorize") {
			t.Fatalf("got Location %q, expected a login redirect", rec.Header().Get("Location"))
		}
		expect(t, env.handlerRan, false)
	})

	t.Run("one cookie of each name behaves as before", func(t *testing.T) {
		fresh := audienceToken(t, valid, nil)
		env := setupSameNameTest(t, "good-refresh", fresh)
		rec := sameNameRequest([][2]string{
			{AccessTokenCookie, audienceToken(t, expired, nil)},
			{RefreshTokenCookie, "good-refresh"},
		}, false)
		expect(t, rec.Code, http.StatusOK)
		expect(t, strings.Join(env.refreshes(), ","), "good-refresh")
	})
}

// TestAuthenticatedRouteNeedsIdentityServiceURL checks that the identity URL
// is required where it is used, with a message that says so.
func TestAuthenticatedRouteNeedsIdentityServiceURL(t *testing.T) {
	mux = http.NewServeMux()
	gateway = nil
	oldAuthClient := AuthClient
	AuthClient = nil
	defer func() { AuthClient = oldAuthClient }()

	// Routes that do not sign people in register without it.
	Get("/healthz", func(w http.ResponseWriter, r *http.Request) error { return nil })
	HandleGRPC(http.NotFoundHandler())

	func() {
		defer func() {
			msg, _ := recover().(string)
			if !strings.Contains(msg, "IDENTITY_SERVICE_URL is not set") || !strings.Contains(msg, `/secure"`) {
				t.Fatalf("got panic %q, expected it to name IDENTITY_SERVICE_URL and the route", msg)
			}
		}()
		AuthenticatedGet("/secure", func(w http.ResponseWriter, r *http.Request) error { return nil })
	}()

	err := requireAuthClient(callbackHandle)(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "http://app.example.com/auth/callback", nil))
	if err == nil || !strings.Contains(err.Error(), "IDENTITY_SERVICE_URL is not set") {
		t.Fatalf("got %v, expected the callback to explain the missing IDENTITY_SERVICE_URL", err)
	}
}

// TestPackageLoadsWithoutIdentityServiceURL starts the test binary again with
// IDENTITY_SERVICE_URL unset: a gRPC-only service must get past package init.
func TestPackageLoadsWithoutIdentityServiceURL(t *testing.T) {
	if os.Getenv("MUX_TEST_NO_IDENTITY_URL") == "1" {
		if AuthClient != nil {
			t.Fatal("AuthClient is set although IDENTITY_SERVICE_URL is not")
		}
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestPackageLoadsWithoutIdentityServiceURL$")
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "IDENTITY_SERVICE_URL=") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Env = append(cmd.Env, "MUX_TEST_NO_IDENTITY_URL=1", "ALIS_OS_PROJECT=test-project")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("package init without IDENTITY_SERVICE_URL failed: %v\n%s", err, out)
	}
}

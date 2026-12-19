package remoteauth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/oauth2"
)

type memoryStore struct {
	mu     sync.Mutex
	values memoryTxn
}
type memoryTxn map[string]Record

func (m memoryTxn) Get(key string) (Record, error) {
	r, ok := m[key]
	if !ok {
		return Record{}, ErrMissing
	}
	return r, nil
}
func (m memoryTxn) Put(key string, r Record) error { m[key] = r; return nil }
func (m memoryTxn) Delete(key string) error        { delete(m, key); return nil }
func (s *memoryStore) Update(_ context.Context, fn func(Transaction) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := memoryTxn{}
	for k, v := range s.values {
		cp[k] = v
	}
	if err := fn(cp); err != nil {
		return err
	}
	s.values = cp
	return nil
}

func TestRemoteTokenLifecycle(t *testing.T) {
	store := &memoryStore{values: memoryTxn{}}
	server, err := NewWithProvider(Config{Origin: "https://ci.example.org", Project: "sample", AllowedEmail: "operator@example.org"}, store, testProvider("https://ci.example.org"), func(w http.ResponseWriter, _ *http.Request, id Identity) { jsonResponse(w, 200, id) })
	if err != nil {
		t.Fatal(err)
	}
	h := server.Handler()
	call := func(method, path string, values url.Values, bearer string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, "https://ci.example.org"+path, strings.NewReader(values.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}
	unauth := call("GET", "/mcp", nil, "")
	if unauth.Code != 401 || !strings.Contains(unauth.Header().Get("WWW-Authenticate"), "oauth-protected-resource") {
		t.Fatalf("missing discovery challenge: %d", unauth.Code)
	}
	verifier := strings.Repeat("a", 43)
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	code := Record{Kind: "code", ClientID: "client", Redirect: "http://127.0.0.1:1234/callback", Challenge: challenge, Email: "operator@example.org", Subject: "subject", Resource: server.resource(), Scope: Scope, Expires: time.Now().Add(time.Minute)}
	_ = store.Update(context.Background(), func(tx Transaction) error { return tx.Put("code:code", code) })
	values := url.Values{"grant_type": {"authorization_code"}, "code": {"code"}, "client_id": {"client"}, "redirect_uri": {code.Redirect}, "code_verifier": {"bad"}, "resource": {server.resource()}}
	if w := call("POST", "/oauth/token", values, ""); w.Code != 400 {
		t.Fatalf("accepted wrong PKCE verifier: %d", w.Code)
	}
	values.Set("code_verifier", verifier)
	values.Set("resource", "https://other.example.org/mcp")
	if w := call("POST", "/oauth/token", values, ""); w.Code != 400 {
		t.Fatalf("accepted wrong resource: %d", w.Code)
	}
	values.Set("resource", server.resource())
	w := call("POST", "/oauth/token", values, "")
	if w.Code != 200 {
		t.Fatalf("token issue failed: %d %s", w.Code, w.Body.String())
	}
	var tokens map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &tokens)
	access := tokens["access_token"].(string)
	refresh := tokens["refresh_token"].(string)
	if w = call("POST", "/oauth/token", values, ""); w.Code != 400 {
		t.Fatal("authorization code replay accepted")
	}
	if w = call("POST", "/mcp", nil, access); w.Code != 200 {
		t.Fatal("valid token denied")
	}
	server.config.AllowedEmail = "other@example.org"
	if w = call("POST", "/mcp", nil, access); w.Code != 401 {
		t.Fatal("removed account retains access")
	}
	server.config.AllowedEmail = "operator@example.org"
	refreshValues := url.Values{"grant_type": {"refresh_token"}, "client_id": {"client"}, "refresh_token": {refresh}, "resource": {server.resource()}}
	w = call("POST", "/oauth/token", refreshValues, "")
	if w.Code != 200 {
		t.Fatalf("refresh failed: %d", w.Code)
	}
	_ = json.Unmarshal(w.Body.Bytes(), &tokens)
	nextAccess := tokens["access_token"].(string)
	if w = call("POST", "/oauth/token", refreshValues, ""); w.Code != 400 {
		t.Fatal("refresh replay accepted")
	}
	if w = call("POST", "/mcp", nil, nextAccess); w.Code != 401 {
		t.Fatal("replayed refresh family retains access")
	}
	// Verify a separate grant's explicit revocation also invalidates its access.
	_ = store.Update(context.Background(), func(tx Transaction) error { return tx.Put("code:second", code) })
	values.Set("code", "second")
	w = call("POST", "/oauth/token", values, "")
	if w.Code != 200 {
		t.Fatal("second grant failed")
	}
	_ = json.Unmarshal(w.Body.Bytes(), &tokens)
	nextAccess = tokens["access_token"].(string)
	if w = call("POST", "/oauth/revoke", url.Values{"token": {tokens["refresh_token"].(string)}, "client_id": {"client"}}, ""); w.Code != 200 {
		t.Fatal("revocation failed")
	}
	if w = call("POST", "/mcp", nil, nextAccess); w.Code != 401 {
		t.Fatal("revoked grant retains access")
	}
}

func TestRedirectValidation(t *testing.T) {
	for _, invalid := range []string{"http://example.org/callback", "https://x@example.org/callback", "https://example.org/callback#fragment", "javascript:alert(1)"} {
		if validRedirect(invalid) {
			t.Errorf("accepted invalid redirect %q", invalid)
		}
	}
	for _, valid := range []string{"https://example.org/callback", "http://127.0.0.1:8080/callback", "http://[::1]:8080/callback"} {
		if !validRedirect(valid) {
			t.Errorf("rejected valid redirect %q", valid)
		}
	}
}

func TestOperatorScopePolicy(t *testing.T) {
	server := &Server{config: Config{AllowedEmail: "viewer@example.org", OperatorEmail: "operator@example.org"}}
	if normalized, ok := normalizeScope("spotci.write spotci.read"); !ok || normalized != "spotci.read spotci.write" {
		t.Fatal("step-up scope cannot be normalized")
	}
	for _, scope := range []string{"spotci.write", "spotci.read other", "bogus"} {
		if _, ok := normalizeScope(scope); ok {
			t.Errorf("unexpected scope allowed: %s", scope)
		}
	}
	if server.allowedScope("viewer@example.org", Scope+" "+WriteScope) {
		t.Fatal("viewer granted write scope")
	}
	if !server.allowedScope("viewer@example.org", Scope) || !server.allowedScope("operator@example.org", Scope+" "+WriteScope) {
		t.Fatal("expected scope denied")
	}
	server.config.OperatorEmail = ""
	if server.allowedScope("operator@example.org", Scope+" "+WriteScope) {
		t.Fatal("removed operator still granted write scope")
	}
}

type googleTokenTransport func(*http.Request) (*http.Response, error)

func (f googleTokenTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestConsentNavigationOriginAndReferrer(t *testing.T) {
	const origin = "https://ci.example.org"
	store := &memoryStore{values: memoryTxn{}}
	server, err := NewWithProvider(Config{Origin: origin, Project: "sample", AllowedEmail: "operator@example.org"}, store, testProvider(origin), func(http.ResponseWriter, *http.Request, Identity) {})
	if err != nil {
		t.Fatal(err)
	}
	browser := "bound-browser-token"
	flow := Record{
		Kind: "google", ClientID: "client", ClientName: "test client",
		Redirect: "http://127.0.0.1:1234/callback", State: "client-state",
		Scope: Scope, Resource: server.resource(), BrowserHash: hash(browser),
		GoogleNonce: "expected-nonce", GoogleVerifier: "google-verifier",
		Expires: time.Now().Add(time.Minute),
	}
	if err := store.Update(context.Background(), func(tx Transaction) error { return tx.Put("google:state", flow) }); err != nil {
		t.Fatal(err)
	}
	server.upstream.Verify = func(_ context.Context, _ *oauth2.Token, nonce string) (Identity, error) {
		if nonce != flow.GoogleNonce {
			t.Fatalf("unexpected login nonce: %s", nonce)
		}
		return Identity{Email: "operator@example.org", Subject: "subject"}, nil
	}
	client := &http.Client{Transport: googleTokenTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() != server.upstream.OAuth.Endpoint.TokenURL {
			t.Fatalf("unexpected Google endpoint: %s", req.URL)
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"access_token":"sample","token_type":"Bearer"}`))}, nil
	})}
	handler := server.Handler()
	callback := httptest.NewRequest("GET", origin+"/oauth/google/callback?state=state&code=google-code", nil)
	callback = callback.WithContext(context.WithValue(callback.Context(), oauth2.HTTPClient, client))
	callback.AddCookie(&http.Cookie{Name: cookieName, Value: browser})
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, callback)
	if response.Code != 200 || response.Header().Get("Referrer-Policy") != "strict-origin" {
		t.Fatalf("consent page status=%d referrer policy=%q", response.Code, response.Header().Get("Referrer-Policy"))
	}
	if got := response.Header().Get("Content-Security-Policy"); got != "default-src 'none'; form-action 'self' http://127.0.0.1:1234; frame-ancestors 'none'; base-uri 'none'" {
		t.Fatalf("consent CSP does not allow exactly the registered redirect origin: %q", got)
	}
	match := regexp.MustCompile(`name="intent" value="([^"]+)"`).FindStringSubmatch(response.Body.String())
	if len(match) != 2 {
		t.Fatal("consent form did not contain a bound intent")
	}
	post := func(requestOrigin, cookie string) *httptest.ResponseRecorder {
		values := url.Values{"intent": {match[1]}, "decision": {"allow"}}
		req := httptest.NewRequest("POST", origin+"/oauth/consent", strings.NewReader(values.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", requestOrigin)
		req.AddCookie(&http.Cookie{Name: cookieName, Value: cookie})
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		return w
	}
	for _, invalidOrigin := range []string{"null", "https://other.example.org", origin + ".evil.example.org"} {
		if w := post(invalidOrigin, browser); w.Code != 403 {
			t.Fatalf("invalid origin %q accepted: %d", invalidOrigin, w.Code)
		}
	}
	if w := post(origin, "wrong-cookie"); w.Code != 400 {
		t.Fatalf("wrong browser accepted: %d", w.Code)
	}
	response = post(origin, browser)
	if response.Code != 302 || response.Header().Get("Referrer-Policy") != "no-referrer" || response.Header().Get("Content-Security-Policy") != contentSecurityPolicy("") {
		t.Fatalf("valid consent failed: status=%d referrer=%q", response.Code, response.Header().Get("Referrer-Policy"))
	}
	redirect, err := url.Parse(response.Header().Get("Location"))
	if err != nil || redirect.Query().Get("code") == "" || redirect.Query().Get("state") != flow.State {
		t.Fatal("consent did not return an authorization code and original state")
	}
	if w := post(origin, browser); w.Code != 400 {
		t.Fatalf("replayed consent accepted: %d", w.Code)
	}
}

func TestRedirectOriginForConsentPolicy(t *testing.T) {
	for redirect, expected := range map[string]string{
		"https://client.example.org:8443/oauth/callback?ignored=example%3B%20form-action%20%2A": "https://client.example.org:8443",
		"https://client.example.org/oauth/callback":                                             "https://client.example.org",
		"http://127.0.0.1:8768/callback":                                                        "http://127.0.0.1:8768",
		"http://localhost:8768/callback":                                                        "http://localhost:8768",
		"http://[::1]:8768/callback":                                                            "http://[::1]:8768",
		"https://bücher.example/path":                                                           "https://xn--bcher-kva.example",
	} {
		got, ok := redirectOrigin(redirect)
		if !ok || got != expected {
			t.Errorf("redirect origin for %q: got %q, expected %q", redirect, got, expected)
		}
	}
	for _, raw := range []string{
		"https://*.example.org/callback",
		"https://example.org:*/callback",
		"https://example.org:99999/callback",
		"https://example.org:0/callback",
		"https://example.org;form-action/callback",
		"https://example.org%0d%0a/callback",
		"https://example.org/path#fragment",
		"https://user@example.org/callback",
		"http://example.org/callback",
	} {
		if _, ok := redirectOrigin(raw); ok || validRedirect(raw) {
			t.Errorf("invalid CSP redirect accepted: %q", raw)
		}
	}
}

func testProvider(origin string) Provider {
	return Provider{CallbackPath: "/oauth/google/callback", OAuth: oauth2.Config{ClientID: "example", ClientSecret: "client-secret", RedirectURL: origin + "/oauth/google/callback", Endpoint: oauth2.Endpoint{AuthURL: "https://accounts.google.com/o/oauth2/v2/auth", TokenURL: "https://oauth2.googleapis.com/token", AuthStyle: oauth2.AuthStyleInParams}}, Verify: func(context.Context, *oauth2.Token, string) (Identity, error) { return Identity{}, nil }}
}

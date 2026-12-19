package consoleauth

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/q32llc/spotci/internal/remoteauth"
	"github.com/q32llc/spotci/internal/state"
	"golang.org/x/oauth2"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (r roundTrip) RoundTrip(req *http.Request) (*http.Response, error) { return r(req) }

func TestSessionRequiresVerifiedOAuthFlow(t *testing.T) {
	origin := "https://console.example"
	var nonce string
	provider := remoteauth.Provider{CallbackPath: "/console/oauth/callback",
		OAuth: oauth2.Config{ClientID: "client", RedirectURL: origin + "/console/oauth/callback", Endpoint: oauth2.Endpoint{AuthURL: "https://identity.example/authorize", TokenURL: "https://identity.example/token", AuthStyle: oauth2.AuthStyleInParams}},
		Verify: func(_ context.Context, _ *oauth2.Token, received string) (remoteauth.Identity, error) {
			if nonce == "" || received != nonce {
				t.Fatal("login nonce did not match")
			}
			return remoteauth.Identity{Email: "operator@example.com", Subject: "verified-subject"}, nil
		},
	}
	login, err := New(origin, "viewer@example.com", "operator@example.com", provider, state.NewMemory())
	if err != nil {
		t.Fatal(err)
	}
	handler := login.Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		email, err := login.Authenticate(r)
		if err != nil {
			t.Fatal(err)
		}
		w.Write([]byte(email))
	}))
	request := func(method, path string, cookies ...*http.Cookie) *http.Request {
		r := httptest.NewRequest(method, origin+path, nil)
		for _, cookie := range cookies {
			r.AddCookie(cookie)
		}
		return r
	}
	forged := httptest.NewRecorder()
	handler.ServeHTTP(forged, request("GET", "/v1/fleet", &http.Cookie{Name: sessionCookie, Value: "forged"}))
	if forged.Code != 401 {
		t.Fatal("forged cookie accepted")
	}
	redirect := httptest.NewRecorder()
	handler.ServeHTTP(redirect, request("GET", "/console/login"))
	if redirect.Code != 302 {
		t.Fatal(redirect.Code)
	}
	target, err := url.Parse(redirect.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	nonce = target.Query().Get("nonce")
	callback := "/console/oauth/callback?state=" + target.Query().Get("state") + "&code=example"
	callbackRequest := request("GET", callback, redirect.Result().Cookies()[0])
	callbackRequest = callbackRequest.WithContext(context.WithValue(callbackRequest.Context(), oauth2.HTTPClient, &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != provider.OAuth.Endpoint.TokenURL {
			t.Fatalf("unexpected endpoint %s", r.URL)
		}
		if err := r.ParseForm(); err != nil || r.Form.Get("code_verifier") == "" {
			t.Fatal("missing PKCE proof")
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"access_token":"access","token_type":"Bearer","id_token":"verified"}`))}, nil
	})}))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, callbackRequest)
	if response.Code != 303 {
		t.Fatalf("callback %d %s", response.Code, response.Body)
	}
	var signed *http.Cookie
	for _, cookie := range response.Result().Cookies() {
		if cookie.Name == sessionCookie {
			signed = cookie
		}
	}
	if signed == nil || !signed.Secure || !signed.HttpOnly {
		t.Fatal("unsafe session cookie")
	}
	authorized := httptest.NewRecorder()
	handler.ServeHTTP(authorized, request("GET", "/v1/fleet", signed))
	if authorized.Code != 200 || authorized.Body.String() != "operator@example.com" {
		t.Fatal("verified session not accepted")
	}
	replay := httptest.NewRecorder()
	handler.ServeHTTP(replay, callbackRequest)
	if replay.Code != 400 {
		t.Fatal("OAuth state replay accepted")
	}
	csrf := httptest.NewRecorder()
	handler.ServeHTTP(csrf, request("POST", "/console/logout", signed))
	if csrf.Code != 403 {
		t.Fatal("cross-origin logout accepted")
	}
	logout := httptest.NewRecorder()
	logoutReq := request("POST", "/console/logout", signed)
	logoutReq.Header.Set("Origin", origin)
	handler.ServeHTTP(logout, logoutReq)
	if logout.Code != 303 {
		t.Fatal(logout.Code)
	}
	expired := httptest.NewRecorder()
	handler.ServeHTTP(expired, request("GET", "/v1/fleet", signed))
	if expired.Code != 401 {
		t.Fatal("revoked session accepted")
	}
}

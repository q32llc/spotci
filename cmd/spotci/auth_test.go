package main

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/oauth2"
)

func TestOAuthCallbackRequiresStateAndCode(t *testing.T) {
	result := make(chan callbackResult, 1)
	handler := oauthCallback("expected", result)
	for _, path := range []string{"/callback?state=wrong&code=code", "/callback?code=code"} {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != 400 || len(result) != 0 {
			t.Fatal("accepted invalid callback state")
		}
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest("GET", "/callback?state=expected&code=one-time-code", nil))
	if w.Code != 200 || len(result) != 1 || (<-result).code != "one-time-code" {
		t.Fatal("valid callback was not accepted")
	}
	if strings.Contains(w.Body.String(), "one-time-code") {
		t.Fatal("authorization code exposed in page")
	}
}

func TestAuthorizationURLScopesAndPKCE(t *testing.T) {
	conf := oauthConfig(operatorCredential{ClientID: "demo.apps.googleusercontent.com", ClientSecret: "test"})
	address := conf.AuthCodeURL("state", oauth2.AccessTypeOffline, oauth2.S256ChallengeOption(oauth2.GenerateVerifier()), oauth2.SetAuthURLParam("prompt", "consent"))
	parsed, err := url.Parse(address)
	if err != nil {
		t.Fatal(err)
	}
	query := parsed.Query()
	for key, want := range map[string]string{"state": "state", "scope": "openid email", "access_type": "offline", "code_challenge_method": "S256", "redirect_uri": oauthRedirect, "prompt": "consent"} {
		if got := query.Get(key); got != want {
			t.Fatalf("%s = %q, want %q", key, got, want)
		}
	}
	if query.Get("code_challenge") == "" || query.Get("client_secret") != "" {
		t.Fatal("missing PKCE or leaked client secret")
	}
}

func TestCredentialStorageIsOwnerOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "spotci", "credentials.json")
	creds := operatorCredential{ClientID: "test.apps.googleusercontent.com", ClientSecret: "test-secret", RefreshToken: "test-refresh", Email: "reader@example.com", Subject: "subject", InstallationURL: "https://spotci.example"}
	if err := writeCredential(path, creds); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("incorrect credential permissions: %v", err)
	}
	got, err := readCredential(path)
	if err != nil || got != creds {
		t.Fatal("credential roundtrip failed")
	}
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err = readCredential(path); err == nil {
		t.Fatal("accepted world-readable credentials")
	}
	if err := os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(filepath.Dir(path), "link.json")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if _, err = readCredential(link); err == nil {
		t.Fatal("accepted symbolic link")
	}
	if _, err = (config{url: "https://other.example", authFile: path}).token(context.Background()); err == nil || !strings.Contains(err.Error(), "different SpotCI installation") {
		t.Fatalf("missing installation binding: %v", err)
	}
}

func TestRefreshValidatesAudienceAndIdentity(t *testing.T) {
	const client = "demo.apps.googleusercontent.com"
	creds := operatorCredential{ClientID: client, ClientSecret: "secret", RefreshToken: "old-refresh", Email: "reader@example.com", Subject: "subject"}
	path := filepath.Join(t.TempDir(), "credentials.json")
	if err := writeCredential(path, creds); err != nil {
		t.Fatal(err)
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	b64 := base64.RawURLEncoding.EncodeToString
	signed := func(audience, subject string) string {
		t.Helper()
		head, _ := json.Marshal(map[string]string{"alg": "RS256", "kid": "spotci-auth-unit"})
		payload, _ := json.Marshal(map[string]any{"iss": "https://accounts.google.com", "aud": audience, "sub": subject,
			"email": creds.Email, "email_verified": true, "exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix()})
		unsigned := b64(head) + "." + b64(payload)
		hash := sha256.Sum256([]byte(unsigned))
		signature, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, hash[:])
		if err != nil {
			t.Fatal(err)
		}
		return unsigned + "." + b64(signature)
	}
	token := signed(client, creds.Subject)
	prior := http.DefaultTransport
	defer func() { http.DefaultTransport = prior }()
	http.DefaultTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		var value any
		switch r.URL.String() {
		case "https://oauth2.googleapis.com/token":
			if err := r.ParseForm(); err != nil {
				t.Fatal(err)
			}
			if r.Form.Get("grant_type") != "refresh_token" || r.Form.Get("client_id") != client || r.Form.Get("refresh_token") != creds.RefreshToken {
				t.Fatal("bad refresh request")
			}
			value = map[string]any{"access_token": "unused", "expires_in": 3600, "token_type": "Bearer", "id_token": token}
		case "https://www.googleapis.com/oauth2/v3/certs":
			value = map[string]any{"keys": []any{map[string]string{"kid": "spotci-auth-unit", "alg": "RS256", "use": "sig", "kty": "RSA", "n": b64(key.N.Bytes()), "e": b64(big.NewInt(int64(key.E)).Bytes())}}}
		default:
			t.Fatalf("unexpected request: %s", r.URL)
		}
		raw, _ := json.Marshal(value)
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(string(raw)))}, nil
	})
	got, err := refreshOperator(context.Background(), path, creds)
	if err != nil || got != token {
		t.Fatalf("refresh with valid identity failed: %v", err)
	}
	token = signed("wrong.apps.googleusercontent.com", creds.Subject)
	if _, err = refreshOperator(context.Background(), path, creds); err == nil || !strings.Contains(err.Error(), "verified") {
		t.Fatalf("accepted wrong audience: %v", err)
	}
	token = signed(client, "another-user")
	if _, err = refreshOperator(context.Background(), path, creds); err == nil || !strings.Contains(err.Error(), "differs") {
		t.Fatalf("accepted changed operator: %v", err)
	}
}

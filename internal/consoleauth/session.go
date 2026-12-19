// Package consoleauth implements an installation-owned browser login backed by
// a verified OAuth identity provider and durable opaque sessions.
package consoleauth

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/q32llc/spotci/internal/contract"
	"github.com/q32llc/spotci/internal/remoteauth"
	"github.com/q32llc/spotci/internal/state"
	"golang.org/x/oauth2"
)

const (
	sessionCookie   = "__Host-spotci-console"
	flowCookie      = "__Host-spotci-console-flow"
	flowLifetime    = 10 * time.Minute
	sessionLifetime = 8 * time.Hour
)

type Login struct {
	origin, allowed, operator string
	provider                  remoteauth.Provider
	store                     state.Backend
	now                       func() time.Time
}

type loginFlow struct {
	BrowserHash, Verifier, Nonce string
	Expires                      time.Time
}

type session struct {
	Email, Subject string
	Expires        time.Time
}

func New(origin, allowed, operator string, provider remoteauth.Provider, store state.Backend) (*Login, error) {
	if allowed == "" || store == nil {
		return nil, errors.New("console login requires an allowed account and session store")
	}
	if err := provider.Validate(origin); err != nil {
		return nil, err
	}
	return &Login{origin: origin, allowed: allowed, operator: operator, provider: provider, store: store, now: time.Now}, nil
}
func (l *Login) allowedEmail(email string) bool {
	return contract.EmailAllowed(l.allowed, email) || contract.EmailAllowed(l.operator, email)
}

func (l *Login) Authenticate(r *http.Request) (string, error) {
	cookie, err := r.Cookie(sessionCookie)
	if err != nil {
		return "", errors.New("sign in required")
	}
	var value session
	err = l.store.Read(r.Context(), func(reader state.Reader) error {
		return get(reader, "console-session", cookie.Value, &value)
	})
	if err != nil || !l.now().Before(value.Expires) || !l.allowedEmail(value.Email) || value.Subject == "" {
		return "", errors.New("sign in required")
	}
	return value.Email, nil
}

// Handler establishes an authenticated browser session before invoking the UI.
func (l *Login) Handler(next http.Handler) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /console/login", l.start)
	mux.HandleFunc("GET "+l.provider.CallbackPath, l.callback)
	mux.HandleFunc("POST /console/logout", l.logout)
	mux.Handle("/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := l.Authenticate(r); err != nil {
			if r.Method == http.MethodGet && !strings.HasPrefix(r.URL.Path, "/v1/") && !strings.HasPrefix(r.URL.Path, "/assets/") {
				http.Redirect(w, r, "/console/login", http.StatusFound)
				return
			}
			http.Error(w, "sign in required", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	}))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if r.Method != http.MethodGet && r.Header.Get("Origin") != l.origin {
			http.Error(w, "origin not allowed", http.StatusForbidden)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func (l *Login) start(w http.ResponseWriter, r *http.Request) {
	stateID, err := random()
	if err != nil {
		http.Error(w, "login unavailable", 503)
		return
	}
	browser, err := random()
	if err != nil {
		http.Error(w, "login unavailable", 503)
		return
	}
	nonce, err := random()
	if err != nil {
		http.Error(w, "login unavailable", 503)
		return
	}
	flow := loginFlow{BrowserHash: hash(browser), Verifier: oauth2.GenerateVerifier(), Nonce: nonce, Expires: l.now().Add(flowLifetime)}
	if err = l.store.Update(r.Context(), func(tx state.Transaction) error { return put(tx, "console-flow", stateID, flow) }); err != nil {
		http.Error(w, "login unavailable", 503)
		return
	}
	setCookie(w, flowCookie, browser, int(flowLifetime.Seconds()))
	http.Redirect(w, r, l.provider.OAuth.AuthCodeURL(stateID, oauth2.S256ChallengeOption(flow.Verifier), oauth2.SetAuthURLParam("nonce", nonce)), http.StatusFound)
}

func (l *Login) callback(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	browser, err := r.Cookie(flowCookie)
	if err != nil || q.Get("state") == "" || q.Get("code") == "" {
		http.Error(w, "invalid login", 400)
		return
	}
	var flow loginFlow
	err = l.store.Update(r.Context(), func(tx state.Transaction) error {
		if err := get(tx, "console-flow", q.Get("state"), &flow); err != nil {
			return err
		}
		if !l.now().Before(flow.Expires) || subtle.ConstantTimeCompare([]byte(flow.BrowserHash), []byte(hash(browser.Value))) != 1 {
			return errors.New("invalid login")
		}
		return tx.Delete(key("console-flow", q.Get("state")))
	})
	setCookie(w, flowCookie, "", -1)
	if err != nil {
		http.Error(w, "invalid login", 400)
		return
	}
	token, err := l.provider.OAuth.Exchange(r.Context(), q.Get("code"), oauth2.VerifierOption(flow.Verifier))
	if err != nil {
		http.Error(w, "sign in failed", 401)
		return
	}
	id, err := l.provider.Verify(r.Context(), token, flow.Nonce)
	if err != nil || !l.allowedEmail(id.Email) || id.Subject == "" {
		http.Error(w, "account access denied", 403)
		return
	}
	idToken, err := random()
	if err != nil {
		http.Error(w, "login unavailable", 503)
		return
	}
	value := session{Email: id.Email, Subject: id.Subject, Expires: l.now().Add(sessionLifetime)}
	if err = l.store.Update(r.Context(), func(tx state.Transaction) error { return put(tx, "console-session", idToken, value) }); err != nil {
		http.Error(w, "login unavailable", 503)
		return
	}
	setCookie(w, sessionCookie, idToken, int(sessionLifetime.Seconds()))
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (l *Login) logout(w http.ResponseWriter, r *http.Request) {
	if cookie, err := r.Cookie(sessionCookie); err == nil {
		if err = l.store.Update(r.Context(), func(tx state.Transaction) error { return tx.Delete(key("console-session", cookie.Value)) }); err != nil {
			http.Error(w, "logout unavailable", 503)
			return
		}
	}
	setCookie(w, sessionCookie, "", -1)
	http.Redirect(w, r, "/console/login", http.StatusSeeOther)
}
func setCookie(w http.ResponseWriter, name, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{Name: name, Value: value, Path: "/", Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode, MaxAge: maxAge})
}
func random() (string, error) {
	var bytes [32]byte
	if _, err := rand.Read(bytes[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(bytes[:]), nil
}
func hash(raw string) string {
	digest := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(digest[:])
}
func key(kind, raw string) state.Key { return state.Key{Kind: kind, Name: hash(raw)} }
func get(reader state.Reader, kind, raw string, dst any) error {
	if raw == "" {
		return errors.New("missing login record")
	}
	data, err := reader.Get(key(kind, raw))
	if err != nil {
		return err
	}
	return json.Unmarshal(data, dst)
}
func put(tx state.Transaction, kind, raw string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return tx.Put(key(kind, raw), data)
}

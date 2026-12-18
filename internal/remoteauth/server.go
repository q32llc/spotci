// Package remoteauth implements the installation's OAuth-protected agent endpoint.
package remoteauth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/q32llc/spotci/internal/contract"
	"golang.org/x/net/idna"
	"golang.org/x/oauth2"
	"google.golang.org/api/idtoken"
)

const (
	Scope           = "spotci.read"
	WriteScope      = "spotci.write"
	accessLifetime  = time.Hour
	refreshLifetime = 180 * 24 * time.Hour
	flowLifetime    = 10 * time.Minute
	cookieName      = "__Host-spotci-mcp"
)

type Identity struct {
	Email, Subject, Role, Scope string
}

type Config struct {
	Origin, Project, GoogleClientID, GoogleClientSecret string
	AllowedEmail, OperatorEmail                         string
}

type Server struct {
	config       Config
	store        Store
	google       oauth2.Config
	verifyGoogle func(context.Context, *oauth2.Token, string) (Identity, error)
	now          func() time.Time
	serveMCP     func(http.ResponseWriter, *http.Request, Identity)
}

func New(cfg Config, store Store, mcp func(http.ResponseWriter, *http.Request, Identity)) (*Server, error) {
	u, err := url.Parse(cfg.Origin)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || cfg.Project == "" || cfg.GoogleClientID == "" || cfg.GoogleClientSecret == "" || cfg.AllowedEmail == "" || store == nil || mcp == nil {
		return nil, errors.New("remote MCP requires HTTPS origin, Google OAuth client, installation and permitted account")
	}
	validator, err := idtoken.NewValidator(context.Background())
	if err != nil {
		return nil, err
	}
	s := &Server{config: cfg, store: store, now: time.Now, serveMCP: mcp}
	s.google = oauth2.Config{
		ClientID: cfg.GoogleClientID, ClientSecret: cfg.GoogleClientSecret,
		RedirectURL: cfg.Origin + "/oauth/google/callback", Scopes: []string{"openid", "email"},
		Endpoint: oauth2.Endpoint{AuthURL: "https://accounts.google.com/o/oauth2/v2/auth", TokenURL: "https://oauth2.googleapis.com/token", AuthStyle: oauth2.AuthStyleInParams},
	}
	s.verifyGoogle = func(ctx context.Context, token *oauth2.Token, nonce string) (Identity, error) {
		raw, _ := token.Extra("id_token").(string)
		p, err := validator.Validate(ctx, raw, cfg.GoogleClientID)
		if err != nil || (p.Issuer != "https://accounts.google.com" && p.Issuer != "accounts.google.com") || p.Subject == "" {
			return Identity{}, errors.New("Google identity could not be verified")
		}
		email, _ := p.Claims["email"].(string)
		verified, _ := p.Claims["email_verified"].(bool)
		received, _ := p.Claims["nonce"].(string)
		if !verified || email == "" || !constant(received, nonce) {
			return Identity{}, errors.New("Google identity or login nonce was invalid")
		}
		return Identity{Email: email, Subject: p.Subject, Role: "viewer", Scope: Scope}, nil
	}
	return s, nil
}

func constant(a, b string) bool { return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }

func randomToken() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b[:]), nil
}

func (s *Server) resource() string { return s.config.Origin + "/mcp" }
func (s *Server) role(email string) string {
	if contract.EmailAllowed(s.config.OperatorEmail, email) {
		return "operator"
	}
	if contract.EmailAllowed(s.config.AllowedEmail, email) {
		return "viewer"
	}
	return ""
}

func normalizeScope(raw string) (string, bool) {
	if raw == "" {
		return Scope, true
	}
	read, write := false, false
	for _, scope := range strings.Fields(raw) {
		switch scope {
		case Scope:
			read = true
		case WriteScope:
			write = true
		default:
			return "", false
		}
	}
	if !read {
		return "", false
	}
	if write {
		return Scope + " " + WriteScope, true
	}
	return Scope, true
}

func HasWrite(scope string) bool { return contains(strings.Fields(scope), WriteScope) }

func (s *Server) allowedScope(email, scope string) bool {
	role := s.role(email)
	return role != "" && (!HasWrite(scope) || role == "operator")
}

func (s *Server) supportedScopes() []string {
	if s.config.OperatorEmail == "" {
		return []string{Scope}
	}
	return []string{Scope, WriteScope}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok\n")) })
	mux.HandleFunc("GET /.well-known/oauth-protected-resource", s.resourceMetadata)
	mux.HandleFunc("GET /.well-known/oauth-protected-resource/mcp", s.resourceMetadata)
	mux.HandleFunc("GET /.well-known/oauth-authorization-server", s.serverMetadata)
	mux.HandleFunc("POST /oauth/register", s.register)
	mux.HandleFunc("GET /oauth/authorize", s.authorize)
	mux.HandleFunc("GET /oauth/google/callback", s.callback)
	mux.HandleFunc("POST /oauth/consent", s.consent)
	mux.HandleFunc("POST /oauth/token", s.token)
	mux.HandleFunc("POST /oauth/revoke", s.revoke)
	mux.HandleFunc("/mcp", s.protected)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Security-Policy", contentSecurityPolicy(""))
		if origin := r.Header.Get("Origin"); origin != "" && origin != s.config.Origin {
			http.Error(w, "origin not allowed", http.StatusForbidden)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		mux.ServeHTTP(w, r)
	})
}

func jsonResponse(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func oauthError(w http.ResponseWriter, status int, code string) {
	jsonResponse(w, status, map[string]string{"error": code})
}

func (s *Server) resourceMetadata(w http.ResponseWriter, _ *http.Request) {
	jsonResponse(w, 200, map[string]any{"resource": s.resource(), "authorization_servers": []string{s.config.Origin}, "scopes_supported": []string{Scope}, "bearer_methods_supported": []string{"header"}, "resource_name": "SpotCI " + s.config.Project})
}

func (s *Server) serverMetadata(w http.ResponseWriter, _ *http.Request) {
	o := s.config.Origin
	jsonResponse(w, 200, map[string]any{"issuer": o, "authorization_endpoint": o + "/oauth/authorize", "token_endpoint": o + "/oauth/token", "registration_endpoint": o + "/oauth/register", "revocation_endpoint": o + "/oauth/revoke", "response_types_supported": []string{"code"}, "grant_types_supported": []string{"authorization_code", "refresh_token"}, "code_challenge_methods_supported": []string{"S256"}, "token_endpoint_auth_methods_supported": []string{"none"}, "revocation_endpoint_auth_methods_supported": []string{"none"}, "scopes_supported": s.supportedScopes(), "authorization_response_iss_parameter_supported": true})
}

// redirectOrigin returns a CSP host source derived only from the validated
// registered redirect. Never interpolate a raw redirect URL into a header.
func redirectOrigin(raw string) (string, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Fragment != "" || u.Opaque != "" {
		return "", false
	}
	host := u.Hostname()
	if u.Scheme != "https" && !(u.Scheme == "http" && (host == "127.0.0.1" || host == "::1" || host == "localhost")) {
		return "", false
	}
	if ip := net.ParseIP(host); ip != nil {
		if strings.Contains(host, ":") {
			host = "[" + ip.String() + "]"
		}
	} else {
		host, err = idna.Lookup.ToASCII(host)
		if err != nil || host == "" {
			return "", false
		}
		// A CSP host source is limited to literal ASCII hostname characters.
		for _, c := range host {
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '-') {
				return "", false
			}
		}
	}
	if port := u.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return "", false
		}
		host += ":" + strconv.Itoa(n)
	}
	return u.Scheme + "://" + host, true
}

func validRedirect(raw string) bool {
	_, ok := redirectOrigin(raw)
	return ok
}

func contentSecurityPolicy(redirect string) string {
	formAction := "'self'"
	if redirect != "" {
		formAction += " " + redirect
	}
	return "default-src 'none'; form-action " + formAction + "; frame-ancestors 'none'; base-uri 'none'"
}

func (s *Server) register(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Redirects  []string `json:"redirect_uris"`
		Name       string   `json:"client_name"`
		AuthMethod string   `json:"token_endpoint_auth_method"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Redirects) == 0 || len(req.Redirects) > 10 || len(req.Name) > 120 || (req.AuthMethod != "" && req.AuthMethod != "none") {
		oauthError(w, 400, "invalid_client_metadata")
		return
	}
	for _, redirect := range req.Redirects {
		if len(redirect) > 2048 || !validRedirect(redirect) {
			oauthError(w, 400, "invalid_redirect_uri")
			return
		}
	}
	id, err := randomToken()
	if err != nil {
		oauthError(w, 500, "server_error")
		return
	}
	err = s.store.Update(r.Context(), func(tx transaction) error {
		return tx.Put("client:"+id, record{Kind: "client", ClientID: id, ClientName: req.Name, Redirects: req.Redirects})
	})
	if err != nil {
		oauthError(w, 503, "temporarily_unavailable")
		return
	}
	jsonResponse(w, 201, map[string]any{"client_id": id, "client_id_issued_at": s.now().Unix(), "client_name": req.Name, "redirect_uris": req.Redirects, "grant_types": []string{"authorization_code", "refresh_token"}, "response_types": []string{"code"}, "token_endpoint_auth_method": "none"})
}

func contains(values []string, value string) bool {
	for _, v := range values {
		if v == value {
			return true
		}
	}
	return false
}

func validChallenge(challenge string) bool {
	b, err := base64.RawURLEncoding.DecodeString(challenge)
	return err == nil && len(b) == sha256.Size && base64.RawURLEncoding.EncodeToString(b) == challenge
}

func (s *Server) validResource(resource string) bool {
	return resource == "" || resource == s.resource()
}

func (s *Server) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	clientID, redirect := q.Get("client_id"), q.Get("redirect_uri")
	var client record
	err := s.store.Update(r.Context(), func(tx transaction) error { var e error; client, e = tx.Get("client:" + clientID); return e })
	if err != nil || !contains(client.Redirects, redirect) || client.Kind != "client" {
		oauthError(w, 400, "invalid_client")
		return
	}
	scope, validScope := normalizeScope(q.Get("scope"))
	if q.Get("response_type") != "code" || q.Get("code_challenge_method") != "S256" || !validChallenge(q.Get("code_challenge")) || !s.validResource(q.Get("resource")) || !validScope || (HasWrite(scope) && s.config.OperatorEmail == "") || len(q.Get("state")) > 2048 {
		oauthError(w, 400, "invalid_request")
		return
	}
	state, err := randomToken()
	if err != nil {
		oauthError(w, 500, "server_error")
		return
	}
	browser, err := randomToken()
	if err != nil {
		oauthError(w, 500, "server_error")
		return
	}
	nonce, err := randomToken()
	if err != nil {
		oauthError(w, 500, "server_error")
		return
	}
	verifier := oauth2.GenerateVerifier()
	flow := record{Kind: "google", ClientID: clientID, ClientName: client.ClientName, Redirect: redirect, Challenge: q.Get("code_challenge"), State: q.Get("state"), Resource: s.resource(), Scope: scope, BrowserHash: hash(browser), GoogleVerifier: verifier, GoogleNonce: nonce, Expires: s.now().Add(flowLifetime)}
	if err = s.store.Update(r.Context(), func(tx transaction) error { return tx.Put("google:"+state, flow) }); err != nil {
		oauthError(w, 503, "temporarily_unavailable")
		return
	}
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: browser, Path: "/", Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode, MaxAge: int(flowLifetime.Seconds())})
	http.Redirect(w, r, s.google.AuthCodeURL(state, oauth2.S256ChallengeOption(verifier), oauth2.SetAuthURLParam("nonce", nonce)), http.StatusFound)
}

func (s *Server) takeFlow(r *http.Request, key, kind string) (record, error) {
	cookie, err := r.Cookie(cookieName)
	if err != nil {
		return record{}, errMissing
	}
	var flow record
	err = s.store.Update(r.Context(), func(tx transaction) error {
		var e error
		flow, e = tx.Get(key)
		if e != nil {
			return e
		}
		if flow.Kind != kind || !s.now().Before(flow.Expires) || !constant(flow.BrowserHash, hash(cookie.Value)) {
			return errMissing
		}
		return tx.Delete(key)
	})
	return flow, err
}

var consentPage = template.Must(template.New("consent").Parse(`<!doctype html><html lang="en"><meta charset="utf-8"><title>Connect to SpotCI</title><main><h1>Connect your agent to SpotCI</h1><p>Account: {{.Email}}</p><p>Installation: {{.Project}}</p><p>Client: {{.Client}}</p><p>Access: Read job status, timelines, fleet and runner information.{{if .Write}} Operate the fleet, including scale, pause, resume, drain and cancel. Changes require preview and confirmation.{{end}}</p><form method="post" action="/oauth/consent"><input type="hidden" name="intent" value="{{.Intent}}"><button name="decision" value="allow">{{if .Write}}Allow read and operate access{{else}}Allow read access{{end}}</button> <button name="decision" value="deny">Cancel</button></form></main></html>`))

func (s *Server) callback(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	flow, err := s.takeFlow(r, "google:"+q.Get("state"), "google")
	if err != nil {
		oauthError(w, 400, "invalid_request")
		return
	}
	if q.Get("error") != "" || q.Get("code") == "" {
		s.redirect(w, r, flow, "", "access_denied")
		return
	}
	token, err := s.google.Exchange(r.Context(), q.Get("code"), oauth2.VerifierOption(flow.GoogleVerifier))
	if err != nil {
		s.redirect(w, r, flow, "", "access_denied")
		return
	}
	id, err := s.verifyGoogle(r.Context(), token, flow.GoogleNonce)
	if err != nil || !s.allowedScope(id.Email, flow.Scope) {
		s.redirect(w, r, flow, "", "access_denied")
		return
	}
	// Chromium also applies form-action to the OAuth redirect following
	// form submission. Permit its exact registered origin on this page only.
	redirect, ok := redirectOrigin(flow.Redirect)
	if !ok {
		oauthError(w, 400, "invalid_redirect_uri")
		return
	}
	flow.Kind = "consent"
	flow.Email = id.Email
	flow.Subject = id.Subject
	flow.GoogleVerifier = ""
	flow.GoogleNonce = ""
	flow.Expires = s.now().Add(flowLifetime)
	intent, err := randomToken()
	if err != nil {
		oauthError(w, 500, "server_error")
		return
	}
	if err = s.store.Update(r.Context(), func(tx transaction) error { return tx.Put("consent:"+intent, flow) }); err != nil {
		oauthError(w, 503, "temporarily_unavailable")
		return
	}
	// A navigation POST from a document with no-referrer serializes its Origin
	// as null. The consent form needs the real same-origin value, while its
	// Google callback URL contains sensitive query parameters.
	w.Header().Set("Referrer-Policy", "strict-origin")
	w.Header().Set("Content-Security-Policy", contentSecurityPolicy(redirect))
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = consentPage.Execute(w, struct {
		Email, Project, Client, Intent string
		Write                          bool
	}{id.Email, s.config.Project, flow.ClientName, intent, HasWrite(flow.Scope)})
}

func (s *Server) consent(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		oauthError(w, 400, "invalid_request")
		return
	}
	flow, err := s.takeFlow(r, "consent:"+r.PostForm.Get("intent"), "consent")
	if err != nil {
		oauthError(w, 400, "invalid_request")
		return
	}
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: "", Path: "/", Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode, MaxAge: -1})
	if r.PostForm.Get("decision") != "allow" || !s.allowedScope(flow.Email, flow.Scope) {
		s.redirect(w, r, flow, "", "access_denied")
		return
	}
	code, err := randomToken()
	if err != nil {
		oauthError(w, 500, "server_error")
		return
	}
	flow.Kind = "code"
	flow.BrowserHash = ""
	flow.Expires = s.now().Add(5 * time.Minute)
	if err = s.store.Update(r.Context(), func(tx transaction) error { return tx.Put("code:"+code, flow) }); err != nil {
		oauthError(w, 503, "temporarily_unavailable")
		return
	}
	s.redirect(w, r, flow, code, "")
}

func (s *Server) redirect(w http.ResponseWriter, r *http.Request, flow record, code, problem string) {
	u, err := url.Parse(flow.Redirect)
	if err != nil || !validRedirect(flow.Redirect) {
		oauthError(w, 400, "invalid_redirect_uri")
		return
	}
	q := u.Query()
	q.Set("iss", s.config.Origin)
	if flow.State != "" {
		q.Set("state", flow.State)
	}
	if problem != "" {
		q.Set("error", problem)
	} else {
		q.Set("code", code)
	}
	u.RawQuery = q.Encode()
	http.Redirect(w, r, u.String(), http.StatusFound)
}

func (s *Server) token(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		oauthError(w, 400, "invalid_request")
		return
	}
	form := r.PostForm
	requestedScope, validScope := normalizeScope(form.Get("scope"))
	if !s.validResource(form.Get("resource")) || !validScope {
		oauthError(w, 400, "invalid_target")
		return
	}
	access, err := randomToken()
	if err != nil {
		oauthError(w, 500, "server_error")
		return
	}
	refresh, err := randomToken()
	if err != nil {
		oauthError(w, 500, "server_error")
		return
	}
	family, err := randomToken()
	if err != nil {
		oauthError(w, 500, "server_error")
		return
	}
	grantType, clientID := form.Get("grant_type"), form.Get("client_id")
	if clientID == "" {
		oauthError(w, 400, "invalid_client")
		return
	}
	if grantType != "authorization_code" && grantType != "refresh_token" {
		oauthError(w, 400, "unsupported_grant_type")
		return
	}
	invalid := false
	issuedScope := ""
	err = s.store.Update(r.Context(), func(tx transaction) error {
		invalid = false
		var grant record
		if grantType == "authorization_code" {
			codeKey := "code:" + form.Get("code")
			g, e := tx.Get(codeKey)
			if e != nil {
				return e
			}
			grant = g
			verifier := form.Get("code_verifier")
			digest := sha256.Sum256([]byte(verifier))
			if grant.Kind != "code" || grant.ClientID != clientID || grant.Redirect != form.Get("redirect_uri") || len(verifier) < 43 || len(verifier) > 128 || !constant(base64.RawURLEncoding.EncodeToString(digest[:]), grant.Challenge) || !s.now().Before(grant.Expires) || !s.allowedScope(grant.Email, grant.Scope) {
				return errMissing
			}
			if e = tx.Delete(codeKey); e != nil {
				return e
			}
			grant.Family = family
		} else {
			key := "refresh:" + form.Get("refresh_token")
			rr, e := tx.Get(key)
			if e != nil {
				return e
			}
			if rr.Kind != "refresh" || rr.ClientID != clientID || !s.now().Before(rr.Expires) {
				return errMissing
			}
			grant, e = tx.Get("family:" + rr.Family)
			if e != nil {
				return e
			}
			if grant.Revoked || !s.now().Before(grant.Expires) || !s.allowedScope(grant.Email, grant.Scope) {
				return errMissing
			}
			if rr.Used {
				grant.Revoked = true
				invalid = true
				return tx.Put("family:"+rr.Family, grant)
			}
			rr.Used = true
			if e = tx.Put(key, rr); e != nil {
				return e
			}
		}
		// All tokens remain bound to this client, resource and current email policy.
		grant.Kind = "family"
		grant.Resource = s.resource()
		if form.Get("scope") != "" && requestedScope != grant.Scope {
			return errMissing
		}
		issuedScope = grant.Scope
		grant.Expires = s.now().Add(refreshLifetime)
		grant.Challenge = ""
		grant.Redirect = ""
		grant.State = ""
		if e := tx.Put("family:"+grant.Family, grant); e != nil {
			return e
		}
		if e := tx.Put("access:"+access, record{Kind: "access", Family: grant.Family, ClientID: clientID, Expires: s.now().Add(accessLifetime)}); e != nil {
			return e
		}
		return tx.Put("refresh:"+refresh, record{Kind: "refresh", Family: grant.Family, ClientID: clientID, Expires: grant.Expires})
	})
	if invalid || errors.Is(err, errMissing) {
		oauthError(w, 400, "invalid_grant")
		return
	}
	if err != nil {
		oauthError(w, 503, "temporarily_unavailable")
		return
	}
	jsonResponse(w, 200, map[string]any{"access_token": access, "token_type": "Bearer", "expires_in": int(accessLifetime.Seconds()), "refresh_token": refresh, "scope": issuedScope})
}

func (s *Server) revoke(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		oauthError(w, 400, "invalid_request")
		return
	}
	token, client := r.PostForm.Get("token"), r.PostForm.Get("client_id")
	if token == "" || client == "" {
		oauthError(w, 400, "invalid_request")
		return
	}
	err := s.store.Update(r.Context(), func(tx transaction) error {
		for _, kind := range []string{"refresh:", "access:"} {
			t, e := tx.Get(kind + token)
			if errors.Is(e, errMissing) {
				continue
			}
			if e != nil {
				return e
			}
			if t.ClientID != client {
				return nil
			}
			g, e := tx.Get("family:" + t.Family)
			if errors.Is(e, errMissing) {
				return nil
			}
			if e != nil {
				return e
			}
			g.Revoked = true
			return tx.Put("family:"+t.Family, g)
		}
		return nil
	})
	if err != nil {
		oauthError(w, 503, "temporarily_unavailable")
		return
	}
	w.WriteHeader(200)
}

func (s *Server) authenticate(ctx context.Context, access string) (Identity, error) {
	var identity Identity
	err := s.store.Update(ctx, func(tx transaction) error {
		t, e := tx.Get("access:" + access)
		if e != nil {
			return e
		}
		if t.Kind != "access" || !s.now().Before(t.Expires) {
			return errMissing
		}
		g, e := tx.Get("family:" + t.Family)
		if e != nil {
			return e
		}
		if g.Kind != "family" || g.Revoked || !s.now().Before(g.Expires) || g.Resource != s.resource() || !s.allowedScope(g.Email, g.Scope) {
			return errMissing
		}
		identity = Identity{Email: g.Email, Subject: g.Subject, Role: s.role(g.Email), Scope: g.Scope}
		return nil
	})
	return identity, err
}

func (s *Server) protected(w http.ResponseWriter, r *http.Request) {
	parts := strings.Fields(r.Header.Get("Authorization"))
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
		s.challenge(w)
		return
	}
	id, err := s.authenticate(r.Context(), parts[1])
	if errors.Is(err, errMissing) {
		s.challenge(w)
		return
	}
	if err != nil {
		oauthError(w, 503, "temporarily_unavailable")
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	s.serveMCP(w, r, id)
}

func (s *Server) challenge(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer resource_metadata="%s/.well-known/oauth-protected-resource/mcp", scope="%s"`, s.config.Origin, Scope))
	oauthError(w, 401, "invalid_token")
}

// ReadJSON enforces a single JSON payload and rejects trailing messages.
func ReadJSON(r io.Reader, v any) error {
	d := json.NewDecoder(r)
	if err := d.Decode(v); err != nil {
		return err
	}
	var extra any
	if err := d.Decode(&extra); err != io.EOF {
		return errors.New("expected a single JSON request")
	}
	return nil
}

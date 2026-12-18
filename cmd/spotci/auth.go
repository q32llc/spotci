package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/q32llc/spotci/internal/jobclient"

	"golang.org/x/oauth2"
	"google.golang.org/api/idtoken"
)

const (
	oauthRedirect     = "http://127.0.0.1:8765/callback"
	oauthClientSuffix = ".apps.googleusercontent.com"
)

type operatorCredential struct {
	ClientID        string `json:"client_id"`
	ClientSecret    string `json:"client_secret"`
	RefreshToken    string `json:"refresh_token"`
	Email           string `json:"email"`
	Subject         string `json:"subject"`
	InstallationURL string `json:"installation_url,omitempty"`
}

func defaultAuthFile() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", errors.New("cannot find config directory; specify --auth-file")
	}
	return filepath.Join(dir, "spotci", "operator-credentials.json"), nil
}

func login(args []string, messages io.Writer) error {
	flags := flag.NewFlagSet("spotci auth login", flag.ContinueOnError)
	flags.SetOutput(messages)
	var clientPath string
	authPath := os.Getenv("SPOTCI_AUTH_FILE")
	installation := os.Getenv("SPOTCI_URL")
	flags.StringVar(&clientPath, "client-id-file", "", "Google Web OAuth client JSON file")
	flags.StringVar(&authPath, "auth-file", authPath, "owner-only local operator credential file")
	flags.StringVar(&installation, "url", installation, "bind credentials to this SpotCI installation URL")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || clientPath == "" {
		return errors.New("usage: spotci auth login --client-id-file PATH [--auth-file PATH] [--url URL]")
	}
	if authPath == "" {
		var err error
		authPath, err = defaultAuthFile()
		if err != nil {
			return err
		}
	}
	if installation != "" {
		installation = strings.TrimRight(installation, "/")
		if _, err := jobclient.New(installation, func(context.Context) (string, error) { return "", nil }); err != nil {
			return err
		}
	}
	creds, err := readOAuthClient(clientPath)
	if err != nil {
		return err
	}
	creds.InstallationURL = installation
	conf := oauthConfig(creds)
	verifier := oauth2.GenerateVerifier()
	stateBytes := make([]byte, 32)
	if _, err := rand.Read(stateBytes); err != nil {
		return errors.New("could not create OAuth state")
	}
	state := base64.RawURLEncoding.EncodeToString(stateBytes)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	code, err := awaitOAuthCode(ctx, state, conf.AuthCodeURL(state, oauth2.AccessTypeOffline, oauth2.S256ChallengeOption(verifier), oauth2.SetAuthURLParam("prompt", "consent")), messages)
	if err != nil {
		return err
	}
	token, err := conf.Exchange(ctx, code, oauth2.VerifierOption(verifier))
	if err != nil {
		return errors.New("Google authorization exchange failed; run spotci auth login again")
	}
	identity, err := checkedIDToken(ctx, token, creds.ClientID)
	if err != nil {
		return err
	}
	if token.RefreshToken == "" {
		return errors.New("Google did not issue an offline refresh credential; run spotci auth login again")
	}
	creds.RefreshToken = token.RefreshToken
	creds.Email = identity.email
	creds.Subject = identity.subject
	if err := writeCredential(authPath, creds); err != nil {
		return err
	}
	fmt.Fprintln(messages, "Signed in as", creds.Email)
	return nil
}

func readOAuthClient(path string) (operatorCredential, error) {
	var file struct {
		Web struct {
			ClientID     string `json:"client_id"`
			ClientSecret string `json:"client_secret"`
		} `json:"web"`
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return operatorCredential{}, errors.New("could not read Google OAuth client file")
	}
	if len(raw) > 1<<20 || json.Unmarshal(raw, &file) != nil || !strings.HasSuffix(file.Web.ClientID, oauthClientSuffix) || file.Web.ClientSecret == "" {
		return operatorCredential{}, errors.New("expected a Google Web OAuth client JSON file with client_id and client_secret")
	}
	return operatorCredential{ClientID: file.Web.ClientID, ClientSecret: file.Web.ClientSecret}, nil
}

func oauthConfig(c operatorCredential) *oauth2.Config {
	return &oauth2.Config{
		ClientID: c.ClientID, ClientSecret: c.ClientSecret, RedirectURL: oauthRedirect,
		Scopes:   []string{"openid", "email"},
		Endpoint: oauth2.Endpoint{AuthURL: "https://accounts.google.com/o/oauth2/v2/auth", TokenURL: "https://oauth2.googleapis.com/token", AuthStyle: oauth2.AuthStyleInParams},
	}
}

type callbackResult struct {
	code string
	err  error
}

func awaitOAuthCode(ctx context.Context, state, authURL string, messages io.Writer) (string, error) {
	listener, err := net.Listen("tcp4", "127.0.0.1:8765")
	if err != nil {
		return "", errors.New("unable to listen on 127.0.0.1:8765; close any existing SpotCI login and retry")
	}
	defer listener.Close()
	result := make(chan callbackResult, 1)
	server := &http.Server{Handler: oauthCallback(state, result), ReadHeaderTimeout: 5 * time.Second}
	serveErr := make(chan error, 1)
	go func() { serveErr <- server.Serve(listener) }()
	defer func() {
		shutdown, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdown); err != nil {
			server.Close()
		}
	}()
	fmt.Fprintln(messages, "Open this URL in your browser to sign in to SpotCI:")
	fmt.Fprintln(messages, authURL)
	select {
	case r := <-result:
		return r.code, r.err
	case <-ctx.Done():
		return "", errors.New("Google sign-in timed out")
	case <-serveErr:
		return "", errors.New("OAuth callback listener stopped unexpectedly")
	}
}

func oauthCallback(state string, result chan<- callbackResult) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /callback", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'")
		if subtle.ConstantTimeCompare([]byte(r.URL.Query().Get("state")), []byte(state)) != 1 {
			http.Error(w, "Invalid sign-in state. Return to SpotCI and retry.", http.StatusBadRequest)
			return
		}
		code := r.URL.Query().Get("code")
		var response callbackResult
		if r.URL.Query().Get("error") != "" || code == "" {
			response.err = errors.New("Google authorization was declined")
			http.Error(w, "Authorization declined. Return to SpotCI.", http.StatusBadRequest)
		} else {
			response.code = code
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			fmt.Fprintln(w, "Authorization received. Return to SpotCI to finish signing in.")
		}
		// Send only the first valid callback. The waiting CLI gracefully shuts
		// down the listener so this response reaches the browser.
		select {
		case result <- response:
		default:
		}
	})
	return mux
}

type googleIdentity struct {
	token, email, subject string
}

func checkedIDToken(ctx context.Context, token *oauth2.Token, clientID string) (googleIdentity, error) {
	raw, ok := token.Extra("id_token").(string)
	if !ok || raw == "" {
		return googleIdentity{}, errors.New("Google did not return an identity token; run spotci auth login again")
	}
	payload, err := idtoken.Validate(ctx, raw, clientID)
	if err != nil {
		return googleIdentity{}, errors.New("Google token could not be verified for this OAuth client")
	}
	return identityFromPayload(raw, payload)
}

func identityFromPayload(raw string, payload *idtoken.Payload) (googleIdentity, error) {
	if payload.Issuer != "https://accounts.google.com" && payload.Issuer != "accounts.google.com" {
		return googleIdentity{}, errors.New("unexpected Google identity issuer")
	}
	email, _ := payload.Claims["email"].(string)
	verified, _ := payload.Claims["email_verified"].(bool)
	if email == "" || !verified || payload.Subject == "" {
		return googleIdentity{}, errors.New("Google identity has no verified email")
	}
	return googleIdentity{token: raw, email: email, subject: payload.Subject}, nil
}

func writeCredential(path string, creds operatorCredential) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return errors.New("could not create local SpotCI credential directory")
	}
	temp, err := os.CreateTemp(dir, ".operator-credentials-*")
	if err != nil {
		return errors.New("could not create local SpotCI credential file")
	}
	defer os.Remove(temp.Name())
	defer temp.Close()
	if err = temp.Chmod(0600); err != nil {
		return errors.New("could not secure local SpotCI credential file")
	}
	if err = json.NewEncoder(temp).Encode(creds); err != nil {
		return errors.New("could not save local SpotCI credentials")
	}
	if err = temp.Sync(); err != nil {
		return errors.New("could not sync local SpotCI credential file")
	}
	if err = temp.Close(); err != nil {
		return errors.New("could not close local SpotCI credential file")
	}
	if err = os.Rename(temp.Name(), path); err != nil {
		return errors.New("could not replace local SpotCI credential file")
	}
	return nil
}

func readCredential(path string) (operatorCredential, error) {
	var creds operatorCredential
	info, err := os.Lstat(path)
	if err != nil {
		return creds, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return creds, errors.New("SpotCI credential file must be a regular owner-only file (chmod 600)")
	}
	file, err := os.Open(path)
	if err != nil {
		return creds, errors.New("could not read local SpotCI credentials")
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(info, opened) || opened.Mode().Perm()&0077 != 0 {
		return creds, errors.New("SpotCI credential file changed while opening; retry the command")
	}
	if err = json.NewDecoder(io.LimitReader(file, 1<<20)).Decode(&creds); err != nil ||
		!strings.HasSuffix(creds.ClientID, oauthClientSuffix) || creds.ClientSecret == "" || creds.RefreshToken == "" || creds.Email == "" || creds.Subject == "" {
		return operatorCredential{}, errors.New("invalid local SpotCI credentials; run spotci auth login again")
	}
	return creds, nil
}

func refreshOperator(ctx context.Context, path string, creds operatorCredential) (string, error) {
	conf := oauthConfig(creds)
	token, err := conf.TokenSource(ctx, &oauth2.Token{RefreshToken: creds.RefreshToken}).Token()
	if err != nil {
		return "", errors.New("Google credential refresh failed; run spotci auth login again")
	}
	identity, err := checkedIDToken(ctx, token, creds.ClientID)
	if err != nil {
		return "", err
	}
	if identity.subject != creds.Subject || !strings.EqualFold(identity.email, creds.Email) {
		return "", errors.New("refreshed Google identity differs from the signed-in operator")
	}
	if token.RefreshToken != "" && token.RefreshToken != creds.RefreshToken {
		current, err := readCredential(path)
		if err != nil || current.RefreshToken != creds.RefreshToken || current.ClientID != creds.ClientID {
			return "", errors.New("SpotCI credentials changed during refresh; retry the command")
		}
		creds.RefreshToken = token.RefreshToken
		if err = writeCredential(path, creds); err != nil {
			return "", err
		}
	}
	return identity.token, nil
}

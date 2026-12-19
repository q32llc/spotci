// Package oidc connects SpotCI's OAuth flows to an AWS Cognito user pool.
package oidc

import (
	"context"
	"crypto/subtle"
	"errors"
	"net/url"
	"strings"

	gooidc "github.com/coreos/go-oidc/v3/oidc"
	"github.com/q32llc/spotci/internal/remoteauth"
	"golang.org/x/oauth2"
)

func New(ctx context.Context, issuer, domain, clientID, origin, callbackPath string) (remoteauth.Provider, error) {
	u, err := url.Parse(domain)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return remoteauth.Provider{}, errors.New("invalid Cognito hosted UI domain")
	}
	provider, err := gooidc.NewProvider(ctx, strings.TrimRight(issuer, "/"))
	if err != nil {
		return remoteauth.Provider{}, err
	}
	verifier := provider.Verifier(&gooidc.Config{ClientID: clientID})
	out := remoteauth.Provider{
		CallbackPath: callbackPath,
		OAuth: oauth2.Config{ClientID: clientID, RedirectURL: origin + callbackPath, Scopes: []string{"openid", "email"}, Endpoint: oauth2.Endpoint{
			AuthURL: domain + "/oauth2/authorize", TokenURL: domain + "/oauth2/token", AuthStyle: oauth2.AuthStyleInParams,
		}},
		Verify: func(ctx context.Context, token *oauth2.Token, nonce string) (remoteauth.Identity, error) {
			raw, _ := token.Extra("id_token").(string)
			verified, err := verifier.Verify(ctx, raw)
			if err != nil {
				return remoteauth.Identity{}, errors.New("Cognito ID token could not be verified")
			}
			var claims struct {
				Email         string `json:"email"`
				EmailVerified bool   `json:"email_verified"`
				TokenUse      string `json:"token_use"`
			}
			if verified.Claims(&claims) != nil || !claims.EmailVerified || claims.Email == "" || claims.TokenUse != "id" || verified.Subject == "" || subtle.ConstantTimeCompare([]byte(verified.Nonce), []byte(nonce)) != 1 {
				return remoteauth.Identity{}, errors.New("Cognito identity or login nonce was invalid")
			}
			return remoteauth.Identity{Email: claims.Email, Subject: verified.Subject}, nil
		},
	}
	return out, out.Validate(origin)
}

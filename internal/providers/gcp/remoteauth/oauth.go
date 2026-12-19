package remoteauth

import (
	"context"
	"crypto/subtle"
	"errors"

	"github.com/q32llc/spotci/internal/remoteauth"
	"golang.org/x/oauth2"
	"google.golang.org/api/idtoken"
)

func GoogleProvider(origin, clientID, clientSecret string) (remoteauth.Provider, error) {
	if clientID == "" || clientSecret == "" {
		return remoteauth.Provider{}, errors.New("Google OAuth client required")
	}
	validator, err := idtoken.NewValidator(context.Background())
	if err != nil {
		return remoteauth.Provider{}, err
	}
	return remoteauth.Provider{
		CallbackPath: "/oauth/google/callback",
		OAuth:        oauth2.Config{ClientID: clientID, ClientSecret: clientSecret, RedirectURL: origin + "/oauth/google/callback", Scopes: []string{"openid", "email"}, Endpoint: oauth2.Endpoint{AuthURL: "https://accounts.google.com/o/oauth2/v2/auth", TokenURL: "https://oauth2.googleapis.com/token", AuthStyle: oauth2.AuthStyleInParams}},
		Verify: func(ctx context.Context, token *oauth2.Token, nonce string) (remoteauth.Identity, error) {
			raw, _ := token.Extra("id_token").(string)
			p, err := validator.Validate(ctx, raw, clientID)
			if err != nil || (p.Issuer != "https://accounts.google.com" && p.Issuer != "accounts.google.com") || p.Subject == "" {
				return remoteauth.Identity{}, errors.New("Google identity could not be verified")
			}
			email, _ := p.Claims["email"].(string)
			verified, _ := p.Claims["email_verified"].(bool)
			received, _ := p.Claims["nonce"].(string)
			if !verified || email == "" || subtle.ConstantTimeCompare([]byte(received), []byte(nonce)) != 1 {
				return remoteauth.Identity{}, errors.New("Google identity or login nonce was invalid")
			}
			return remoteauth.Identity{Email: email, Subject: p.Subject, Role: "viewer", Scope: remoteauth.Scope}, nil
		},
	}, nil
}

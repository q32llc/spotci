package remoteauth

import (
	"context"
	"errors"
	"net/url"
	"strings"

	"golang.org/x/oauth2"
)

// Provider specifies an upstream identity service. OAuth flow state, client
// registration, consent, and grant storage are shared across providers.
type Provider struct {
	OAuth        oauth2.Config
	CallbackPath string
	Verify       func(context.Context, *oauth2.Token, string) (Identity, error)
}

func (p Provider) Validate(origin string) error {
	if p.OAuth.ClientID == "" || p.Verify == nil || !strings.HasPrefix(p.CallbackPath, "/") || p.OAuth.RedirectURL != origin+p.CallbackPath {
		return errors.New("invalid OAuth identity provider")
	}
	for _, endpoint := range []string{p.OAuth.Endpoint.AuthURL, p.OAuth.Endpoint.TokenURL} {
		u, err := url.Parse(endpoint)
		if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.Fragment != "" {
			return errors.New("identity provider endpoints require HTTPS")
		}
	}
	return nil
}

// Package worker defines the provider-independent supervisor boot contract.
package worker

import (
	"context"
	"errors"
	"net/http"
	"net/url"
)

// Identity identifies the worker generation and its trusted controller endpoint.
type Identity struct {
	InstanceID    string
	InstanceName  string
	ControllerURL string
	Generation    int64
}

// Validate checks the identity before the supervisor sends any authenticated requests.
func (i Identity) Validate() error {
	target, err := url.Parse(i.ControllerURL)
	if err != nil || target.Scheme != "https" || target.Hostname() == "" || target.User != nil ||
		target.RawQuery != "" || target.ForceQuery || target.Fragment != "" {
		return errors.New("invalid controller URL")
	}
	if i.InstanceID == "" || i.InstanceName == "" || i.Generation <= 0 {
		return errors.New("missing instance identity or generation")
	}
	return nil
}

// Boot supplies the worker's identity, authenticates controller requests, and
// watches for provider interruption notices until the context is canceled.
// Authorize may sign the full request, including its body, using its GetBody
// function. WatchInterruption calls interrupt when execution must stop.
type Boot interface {
	Discover(context.Context) (Identity, error)
	Authorize(context.Context, *http.Request) error
	WatchInterruption(context.Context, func())
}

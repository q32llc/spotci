// Package jobclient reads the authenticated SpotCI job API.
package jobclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/q32llc/spotci/internal/contract"
)

type TokenSource func(context.Context) (string, error)

type Client struct {
	base       string
	token      TokenSource
	http       *http.Client
	controller bool
}

type HTTPError struct{ Status int }

func (e *HTTPError) Error() string {
	switch e.Status {
	case http.StatusUnauthorized, http.StatusForbidden:
		return "access denied; check Google identity and IAP programmatic access"
	case http.StatusNotFound:
		return "job not found"
	default:
		return fmt.Sprintf("job API returned HTTP %d", e.Status)
	}
}

func New(base string, token TokenSource) (*Client, error) {
	u, err := url.Parse(base)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return nil, errors.New("invalid SpotCI URL; use the installation origin")
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && (u.Hostname() == "localhost" || u.Hostname() == "127.0.0.1" || u.Hostname() == "::1")) {
		return nil, errors.New("SpotCI URL must use HTTPS")
	}
	if token == nil {
		return nil, errors.New("SpotCI identity token source is required")
	}
	return &Client{base: strings.TrimRight(base, "/"), token: token, http: &http.Client{
		Timeout: 20 * time.Second,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}}, nil
}

func NewController(base string, token TokenSource) (*Client, error) {
	c, err := New(base, token)
	if err != nil {
		return nil, err
	}
	c.controller = true
	return c, nil
}

func (c *Client) Get(ctx context.Context, id int64) (contract.Job, error) {
	var job contract.Job
	if id <= 0 {
		return job, errors.New("job ID must be positive")
	}
	token, err := c.token(ctx)
	if err != nil {
		return job, err
	}
	if token == "" {
		return job, errors.New("Google identity token is empty")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+contract.JobsPath+strconv.FormatInt(id, 10), nil)
	if err != nil {
		return job, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	// The controller needs the original signature if Cloud Run IAM strips it.
	if c.controller {
		req.Header.Set("X-SpotCI-Identity", token)
	}
	res, err := c.http.Do(req)
	if err != nil {
		return job, fmt.Errorf("job API unavailable: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return job, &HTTPError{Status: res.StatusCode}
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(&job); err != nil {
		return job, errors.New("invalid job API response")
	}
	if job.ID != id {
		return contract.Job{}, errors.New("job API returned a different job")
	}
	return job, nil
}

func (c *Client) Link(id int64) string {
	return c.base + "/jobs/" + strconv.FormatInt(id, 10)
}

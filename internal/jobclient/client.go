// Package jobclient reads the authenticated SpotCI job API.
package jobclient

import (
	"bytes"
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
type RequestSigner func(context.Context, *http.Request) error

type Client struct {
	base            string
	token           TokenSource
	signer          RequestSigner
	http            *http.Client
	controller      bool
	expectedAccount string
	actor, scope    string
}

type HTTPError struct {
	Status  int
	Message string
}

func (e *HTTPError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	switch e.Status {
	case http.StatusUnauthorized, http.StatusForbidden:
		return "access denied; check installation identity and API permissions"
	case http.StatusConflict:
		return "authenticated identity conflicts with selected account; select the matching profile or account"
	case http.StatusNotFound:
		return "job not found"
	default:
		return fmt.Sprintf("job API returned HTTP %d", e.Status)
	}
}

func New(base string, token TokenSource) (*Client, error) {
	if token == nil {
		return nil, errors.New("SpotCI identity token source is required")
	}
	c, err := newClient(base)
	if err != nil {
		return nil, err
	}
	c.token = token
	return c, nil
}

// NewSigned uses a request authentication mechanism such as AWS SigV4.
func NewSigned(base string, signer RequestSigner) (*Client, error) {
	if signer == nil {
		return nil, errors.New("SpotCI request signer is required")
	}
	c, err := newClient(base)
	if err != nil {
		return nil, err
	}
	c.signer = signer
	c.controller = true
	return c, nil
}

func newClient(base string) (*Client, error) {
	u, err := url.Parse(base)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return nil, errors.New("invalid SpotCI URL; use the installation origin")
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && (u.Hostname() == "localhost" || u.Hostname() == "127.0.0.1" || u.Hostname() == "::1")) {
		return nil, errors.New("SpotCI URL must use HTTPS")
	}
	return &Client{base: strings.TrimRight(base, "/"), http: &http.Client{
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

func (c *Client) ExpectAccount(account string) { c.expectedAccount = account }

// ForActor binds a verified gateway principal to an isolated controller client.
func (c *Client) ForActor(actor, scope string) *Client {
	copy := *c
	copy.actor, copy.scope = actor, scope
	return &copy
}

func (c *Client) Get(ctx context.Context, id int64) (contract.Job, error) {
	var job contract.Job
	if id <= 0 {
		return job, errors.New("job ID must be positive")
	}
	if err := c.read(ctx, contract.JobsPath+strconv.FormatInt(id, 10), nil, &job); err != nil {
		return job, err
	}
	if job.ID != id {
		return contract.Job{}, errors.New("job API returned a different job")
	}
	return job, nil
}

func (c *Client) Link(id int64) string {
	return c.base + "/jobs/" + strconv.FormatInt(id, 10)
}

// Read performs a bounded read against the versioned operations API.
func (c *Client) Read(ctx context.Context, path string, query url.Values) (map[string]any, error) {
	var result map[string]any
	if err := c.read(ctx, path, query, &result); err != nil {
		return nil, err
	}
	return result, nil
}

func (c *Client) read(ctx context.Context, path string, query url.Values, result any) error {
	return c.request(ctx, http.MethodGet, path, query, nil, result)
}

func (c *Client) Write(ctx context.Context, path string, body any) (map[string]any, error) {
	if path != contract.OperationPreviewPath && path != contract.OperationCommitPath {
		return nil, errors.New("invalid operation write path")
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	var result map[string]any
	err = c.request(ctx, http.MethodPost, path, nil, bytes.NewReader(raw), &result)
	return result, err
}

func (c *Client) request(ctx context.Context, method, path string, query url.Values, body io.Reader, result any) error {
	if !strings.HasPrefix(path, "/v1/") || strings.Contains(path, "..") || strings.ContainsAny(path, "?#") {
		return errors.New("invalid operations path")
	}
	if len(query) > 0 {
		path += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.expectedAccount != "" {
		req.Header.Set("X-SpotCI-Expected-Account", c.expectedAccount)
	}
	// The controller needs the original signature if Cloud Run IAM strips it.
	if c.controller {
		if c.actor != "" {
			req.Header.Set(contract.ActorHeader, c.actor)
			req.Header.Set(contract.ScopeHeader, c.scope)
		}
	}
	if c.signer != nil {
		if err := c.signer(ctx, req); err != nil {
			return err
		}
	} else {
		token, err := c.token(ctx)
		if err != nil {
			return err
		}
		if token == "" {
			return errors.New("SpotCI identity token is empty")
		}
		req.Header.Set("Authorization", "Bearer "+token)
		if c.controller {
			req.Header.Set("X-SpotCI-Identity", token)
		}
	}
	res, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("job API unavailable: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		apiErr := &HTTPError{Status: res.StatusCode}
		if strings.HasPrefix(path, "/v1/operations") || strings.HasPrefix(path, contract.AuditPath) {
			switch res.StatusCode {
			case 400:
				apiErr.Message = "Invalid operation parameters or confirmation."
			case 401, 403:
				apiErr.Message = "Operator permission and write scope required for changes."
			case 404:
				apiErr.Message = "Operation or target not found."
			case 409:
				apiErr.Message = "Target changed, intent expired, or retry key conflicts; review the operation and preview again if needed."
			case 503:
				apiErr.Message = "Operation unavailable; retry with the same idempotency key if confirming."
			}

			var failure struct {
				Error   string `json:"error"`
				Message string `json:"message"`
			}
			if json.NewDecoder(io.LimitReader(res.Body, 16<<10)).Decode(&failure) == nil {
				if failure.Message != "" {
					apiErr.Message = failure.Message
				} else if failure.Error != "" {
					apiErr.Message = failure.Error
				}
			}
		}
		return apiErr
	}
	decoder := json.NewDecoder(io.LimitReader(res.Body, 4<<20))
	decoder.UseNumber()
	if err := decoder.Decode(result); err != nil {
		return errors.New("invalid job API response")
	}
	return nil
}

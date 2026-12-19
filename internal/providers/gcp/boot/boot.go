// Package boot implements the Google Compute Engine supervisor boot contract.
package boot

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/q32llc/spotci/internal/worker"
)

const MetadataURL = "http://metadata.google.internal/computeMetadata/v1/"

type Driver struct {
	client *http.Client
	base   string
}

func New(client *http.Client, metadataBase string) *Driver {
	return &Driver{client: client, base: strings.TrimRight(metadataBase, "/") + "/"}
}

func (d *Driver) metadata(ctx context.Context, path string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.base+path, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Metadata-Flavor", "Google")
	resp, err := d.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("metadata HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	return strings.TrimSpace(string(body)), err
}

func (d *Driver) Discover(ctx context.Context) (worker.Identity, error) {
	id := worker.Identity{Generation: 1}
	var err error
	id.InstanceID, err = d.metadata(ctx, "instance/id")
	if err != nil {
		return worker.Identity{}, err
	}
	id.InstanceName, err = d.metadata(ctx, "instance/name")
	if err != nil {
		return worker.Identity{}, err
	}
	id.ControllerURL, err = d.metadata(ctx, "instance/attributes/spotci-controller-url")
	if err != nil {
		return worker.Identity{}, err
	}
	if err = id.Validate(); err != nil {
		return worker.Identity{}, err
	}
	target, _ := url.Parse(id.ControllerURL)
	if target.Path != "" {
		return worker.Identity{}, errors.New("invalid controller URL in instance metadata")
	}
	return id, nil
}

func (d *Driver) Authorize(ctx context.Context, req *http.Request) error {
	audience := req.URL.Scheme + "://" + req.URL.Host
	token, err := d.metadata(ctx, "instance/service-accounts/default/identity?format=full&audience="+url.QueryEscape(audience))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-SpotCI-Identity", token)
	return nil
}

// The existing GCE service handles shutdown through SIGTERM. The supervisor's
// signal context also stops this watcher.
func (d *Driver) WatchInterruption(ctx context.Context, _ func()) {
	<-ctx.Done()
}

var _ worker.Boot = (*Driver)(nil)

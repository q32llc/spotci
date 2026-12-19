package compute

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/q32llc/spotci/internal/fleet"
	"github.com/q32llc/spotci/internal/providers/gcp/internal/jsonhttp"
)

func (g *Provider) retirementRequestID(instance fleet.Instance) string {
	key := strings.Join([]string{"spotci:gcp:retire:v1", g.project, g.region, g.pool, instance.ID, strconv.FormatInt(instance.EffectiveGeneration(), 10)}, "\x00")
	digest := sha256.Sum256([]byte(key))
	digest[6] = (digest[6] & 0x0f) | 0x40
	digest[8] = (digest[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", digest[:4], digest[4:6], digest[6:8], digest[8:10], digest[10:16])
}

// instanceReference checks that the requested instance URL belongs to this
// project's regional compute scope. MIG membership is verified separately.
func (g *Provider) instanceReference(instance fleet.Instance) (string, error) {
	id, err := strconv.ParseUint(instance.ID, 10, 64)
	if err != nil || id == 0 || instance.EffectiveGeneration() != 1 || instance.Name == "" {
		return "", errors.New("GCP worker retirement requires an immutable instance identity")
	}
	parsed, err := url.Parse(instance.URL)
	if err != nil || parsed.Scheme != "https" || (parsed.Host != "compute.googleapis.com" && parsed.Host != "www.googleapis.com") ||
		parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || parsed.EscapedPath() != parsed.Path {
		return "", errors.New("GCP worker retirement requires a scoped compute instance URL")
	}
	parts := strings.Split(strings.TrimPrefix(parsed.Path, "/"), "/")
	if len(parts) != 8 || parts[0] != "compute" || parts[1] != "v1" || parts[2] != "projects" || parts[3] != g.project ||
		parts[4] != "zones" || !strings.HasPrefix(parts[5], g.region+"-") || parts[6] != "instances" || parts[7] != instance.Name {
		return "", errors.New("GCP worker identity is outside the configured project or region")
	}
	return parsed.Path, nil
}

// Delete requests retirement of a specific observed incarnation. GCE's MIG
// API accepts name-based instance URLs, so check live membership and the
// instance's immutable numeric identity immediately before the mutation.
// requestId makes retries of an ambiguous response refer to the same action.
func (g *Provider) Delete(ctx context.Context, instance fleet.Instance) error {
	reference, err := g.instanceReference(instance)
	if err != nil {
		return err
	}
	observation, err := g.Observe(ctx)
	if err != nil {
		return err
	}
	var current *fleet.Instance
	unresolved := false
	for i := range observation.Instances {
		member := &observation.Instances[i]
		if member.ID == instance.ID {
			if current != nil {
				return errors.New("duplicate GCP worker identity in managed group")
			}
			current = member
		}
		if member.ID == "" && member.Name == instance.Name {
			unresolved = true
		}
	}
	if current == nil {
		if unresolved {
			return errors.New("GCP worker membership identity is still unresolved")
		}
		// No exact live incarnation remains to retire. The caller reobserves
		// desired capacity and never decrements it based on this absence alone.
		return nil
	}
	currentReference, err := g.instanceReference(*current)
	if err != nil {
		return err
	}
	if reference != currentReference || current.Name != instance.Name || current.EffectiveGeneration() != instance.EffectiveGeneration() {
		return errors.New("GCP worker identity changed during retirement")
	}
	if current.Action == fleet.ActionRetiring {
		return nil
	}
	if !current.Settled() {
		return errors.New("GCP worker retirement is awaiting a settled instance")
	}
	var native struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if err := jsonhttp.Request(ctx, g.http, http.MethodGet, current.URL, nil, &native); err != nil {
		var status *jsonhttp.Error
		if errors.As(err, &status) && status.Status == http.StatusNotFound {
			return nil
		}
		return err
	}
	if native.ID == "" || native.Name != instance.Name {
		return errors.New("GCP instance identity could not be confirmed")
	}
	if native.ID != instance.ID {
		// The VM name was reused by a new incarnation. Do not submit its URL.
		return nil
	}
	endpoint := g.group() + "/deleteInstances?requestId=" + g.retirementRequestID(instance)
	return jsonhttp.Request(ctx, g.http, http.MethodPost, endpoint, map[string]any{"instances": []string{current.URL}}, nil)
}

package identity

import (
	"errors"
	"net/http"
	"strings"

	"github.com/q32llc/spotci/internal/identity"
	"google.golang.org/api/idtoken"
)

// Verify validates the existing GCP service-account or instance identity proof.
func Verify(r *http.Request, audience string) (identity.Claims, error) {
	token := r.Header.Get("X-SpotCI-Identity")
	if token == "" {
		token = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	}
	if token == "" {
		return identity.Claims{}, errors.New("missing identity")
	}
	p, err := idtoken.Validate(r.Context(), token, audience)
	if err != nil {
		return identity.Claims{}, err
	}
	if p.Issuer != "https://accounts.google.com" && p.Issuer != "accounts.google.com" {
		return identity.Claims{}, errors.New("unexpected token issuer")
	}
	str := func(m map[string]any, k string) string {
		v, _ := m[k].(string)
		return v
	}
	google, _ := p.Claims["google"].(map[string]any)
	compute, _ := google["compute_engine"].(map[string]any)
	return identity.Claims{Principal: str(p.Claims, "email"), Account: str(compute, "project_id"), InstanceID: str(compute, "instance_id"), InstanceName: str(compute, "instance_name")}, nil
}

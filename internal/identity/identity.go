// Package identity defines the verified identity presented to controller routes.
package identity

import "net/http"

// Claims contains only values established by a trusted verifier. Principal
// identifies the caller, such as a service account or a cloud workload role.
// Account scopes instance identities to their cloud account or project.
type Claims struct {
	Principal    string
	Subject      string
	Account      string
	InstanceID   string
	InstanceName string
}

// Verifier authenticates the request for the intended controller audience.
// Implementations may inspect signed HTTP headers or trusted runtime context.
type Verifier func(r *http.Request, audience string) (Claims, error)

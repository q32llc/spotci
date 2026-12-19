package platform

import (
	"errors"
	"github.com/q32llc/spotci/internal/contract"
	"net/http"

	"github.com/q32llc/spotci/internal/identity"
)

func (s *Server) authorize(r *http.Request, allowed ...string) (identity.Claims, error) {
	id, err := s.verify(r, s.cfg.ControllerURL)
	if err == nil && id.Principal != "" {
		for _, principal := range allowed {
			if id.Principal == principal {
				return id, nil
			}
		}
	}
	return identity.Claims{}, errors.New("identity denied")
}

// Direct operator clients use their authenticated role as the actor.
func (s *Server) whoamiHTTP(w http.ResponseWriter, r *http.Request) {
	id, err := s.authorize(r, s.cfg.APISA, s.cfg.MCPSA, s.cfg.OperatorPrincipal)
	if err != nil {
		fail(w, 403, "identity denied")
		return
	}
	role := "viewer"
	scope := []string{"spotci.read"}
	if s.cfg.OperatorPrincipal != "" && id.Principal == s.cfg.OperatorPrincipal {
		role = "operator"
		scope = append(scope, contract.WriteScope)
	}
	writeJSON(w, map[string]any{"account": id.Principal, "subject": id.Subject, "project": s.cfg.Project, "pool": s.cfg.Pool, "provider": s.cfg.WorkerDriver(), "installation_id": s.cfg.InstallationID, "role": role, "scopes": scope, "health": "healthy"})
}

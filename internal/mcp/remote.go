package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/q32llc/spotci/internal/jobclient"
	"github.com/q32llc/spotci/internal/remoteauth"
)

type remoteReader struct {
	api              *jobclient.Client
	identity         remoteauth.Identity
	project, console string
}

func (r remoteReader) Link(id int64) string { return r.console + "/jobs/" + strconv.FormatInt(id, 10) }

func (r remoteReader) Read(ctx context.Context, path string, query url.Values) (map[string]any, error) {
	if path == "/v1/whoami" || path == "/v1/doctor" {
		fleet, err := r.api.Read(ctx, "/v1/fleet", nil)
		if err != nil {
			return nil, err
		}
		result := map[string]any{"account": r.identity.Email, "project": r.project, "installation_id": fleet["installation_id"], "role": r.identity.Role, "scopes": strings.Fields(r.identity.Scope), "server_version": "0.6.0", "observed_at": fleet["observed_at"], "health": fleet["health"]}
		if path == "/v1/doctor" {
			if parity, ok := fleet["runner_parity"]; ok {
				result["runner_parity"] = parity
			}
		}
		return result, nil
	}
	return r.api.Read(ctx, path, query)
}

func (r remoteReader) Write(ctx context.Context, path string, body any) (map[string]any, error) {
	if r.identity.Role != "operator" || !remoteauth.HasWrite(r.identity.Scope) {
		return nil, errors.New("operator write access required")
	}
	return r.api.Write(ctx, path, body)
}

// RemoteHandler is the shared authenticated JSON-RPC transport for cloud gateways.
func RemoteHandler(api *jobclient.Client, project, console, origin string) func(http.ResponseWriter, *http.Request, remoteauth.Identity) {
	return func(w http.ResponseWriter, req *http.Request, identity remoteauth.Identity) {
		var rpc Request
		w.Header().Set("Content-Type", "application/json")
		if err := remoteauth.ReadJSON(req.Body, &rpc); err != nil {
			w.WriteHeader(400)
			_ = json.NewEncoder(w).Encode(Response{JSONRPC: "2.0", Error: &RPCError{Code: -32700, Message: "Invalid JSON request"}})
			return
		}
		if len(rpc.ID) == 0 && strings.HasPrefix(rpc.Method, "notifications/") {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		if len(rpc.ID) == 0 {
			w.WriteHeader(400)
			_ = json.NewEncoder(w).Encode(Response{JSONRPC: "2.0", Error: &RPCError{Code: -32600, Message: "Request ID required"}})
			return
		}
		if RequiresWriteScope(rpc) && !remoteauth.HasWrite(identity.Scope) {
			w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer error="insufficient_scope", resource_metadata="%s/.well-known/oauth-protected-resource/mcp", scope="%s %s"`, origin, remoteauth.Scope, remoteauth.WriteScope))
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "insufficient_scope"})
			return
		}
		resp := Dispatch(req.Context(), rpc, remoteReader{api: api.ForActor(identity.Email, identity.Scope), identity: identity, project: project, console: console})
		_ = json.NewEncoder(w).Encode(resp)
	}
}

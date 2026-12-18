package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/q32llc/spotci/internal/jobclient"
	"github.com/q32llc/spotci/internal/mcp"
	"github.com/q32llc/spotci/internal/remoteauth"
)

type reader struct {
	api              *jobclient.Client
	identity         remoteauth.Identity
	project, console string
}

func (r reader) Link(id int64) string { return r.console + "/jobs/" + strconv.FormatInt(id, 10) }

func (r reader) Read(ctx context.Context, path string, query url.Values) (map[string]any, error) {
	if path == "/v1/whoami" || path == "/v1/doctor" {
		fleet, err := r.api.Read(ctx, "/v1/fleet", nil)
		if err != nil {
			return nil, err
		}
		return map[string]any{"account": r.identity.Email, "project": r.project, "installation_id": fleet["installation_id"], "role": r.identity.Role, "scopes": strings.Fields(r.identity.Scope), "server_version": "0.3.0", "observed_at": fleet["observed_at"], "health": fleet["health"]}, nil
	}
	return r.api.Read(ctx, path, query)
}

func (r reader) Write(ctx context.Context, path string, body any) (map[string]any, error) {
	if r.identity.Role != "operator" || !remoteauth.HasWrite(r.identity.Scope) {
		return nil, errors.New("operator write access required")
	}
	return r.api.Write(ctx, path, body)
}

func main() {
	project, controller, console := os.Getenv("PROJECT_ID"), os.Getenv("CONTROLLER_URL"), os.Getenv("CONSOLE_URL")
	origin := os.Getenv("MCP_ORIGIN")
	secretPath := os.Getenv("GOOGLE_OAUTH_CLIENT_FILE")
	if project == "" || controller == "" || console == "" || origin == "" || secretPath == "" {
		log.Fatal("MCP installation configuration is incomplete")
	}
	var creds struct {
		Web struct {
			ClientID     string `json:"client_id"`
			ClientSecret string `json:"client_secret"`
		} `json:"web"`
	}
	raw, err := os.ReadFile(secretPath)
	if err != nil || len(raw) > 1<<20 || json.Unmarshal(raw, &creds) != nil {
		log.Fatal("invalid MCP Google OAuth client configuration")
	}
	store, err := remoteauth.NewDatastore(context.Background(), project, "spotci-mcp-auth")
	if err != nil {
		log.Fatal("MCP authorization database unavailable")
	}
	api, err := jobclient.NewController(controller, func(ctx context.Context) (string, error) { return metadataToken(ctx, controller) })
	if err != nil {
		log.Fatal(err)
	}
	server, err := remoteauth.New(remoteauth.Config{Origin: origin, Project: project, GoogleClientID: creds.Web.ClientID, GoogleClientSecret: creds.Web.ClientSecret, AllowedEmail: os.Getenv("MCP_ALLOWED_EMAIL"), OperatorEmail: os.Getenv("SPOTCI_OPERATOR_EMAIL")}, store,
		func(w http.ResponseWriter, req *http.Request, identity remoteauth.Identity) {
			var rpc mcp.Request
			w.Header().Set("Content-Type", "application/json")
			if err := remoteauth.ReadJSON(req.Body, &rpc); err != nil {
				w.WriteHeader(400)
				_ = json.NewEncoder(w).Encode(mcp.Response{JSONRPC: "2.0", Error: &mcp.RPCError{Code: -32700, Message: "Invalid JSON request"}})
				return
			}
			if len(rpc.ID) == 0 && strings.HasPrefix(rpc.Method, "notifications/") {
				w.WriteHeader(http.StatusAccepted)
				return
			}
			if len(rpc.ID) == 0 {
				w.WriteHeader(400)
				_ = json.NewEncoder(w).Encode(mcp.Response{JSONRPC: "2.0", Error: &mcp.RPCError{Code: -32600, Message: "Request ID required"}})
				return
			}
			if mcp.RequiresWriteScope(rpc) && !remoteauth.HasWrite(identity.Scope) {
				w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer error="insufficient_scope", resource_metadata="%s/.well-known/oauth-protected-resource/mcp", scope="%s %s"`, origin, remoteauth.Scope, remoteauth.WriteScope))
				w.WriteHeader(http.StatusForbidden)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "insufficient_scope"})
				return
			}
			resp := mcp.Dispatch(req.Context(), rpc, reader{api: api.ForActor(identity.Email, identity.Scope), identity: identity, project: project, console: console})
			_ = json.NewEncoder(w).Encode(resp)
		})
	if err != nil {
		log.Fatal(err)
	}
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	httpServer := &http.Server{Addr: ":" + port, Handler: server.Handler(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 60 * time.Second, IdleTimeout: 60 * time.Second}
	log.Fatal(httpServer.ListenAndServe())
}

func metadataToken(ctx context.Context, audience string) (string, error) {
	endpoint := "http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/identity?audience=" + url.QueryEscape(audience)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Metadata-Flavor", "Google")
	client := http.Client{Timeout: 5 * time.Second, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("controller identity unavailable: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return "", errors.New("controller identity unavailable")
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, 16<<10))
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(raw)), nil
}

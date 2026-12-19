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
	"strings"
	"time"

	"github.com/q32llc/spotci/internal/jobclient"
	"github.com/q32llc/spotci/internal/mcp"
	gcpremoteauth "github.com/q32llc/spotci/internal/providers/gcp/remoteauth"
	"github.com/q32llc/spotci/internal/remoteauth"
)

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
	store, err := gcpremoteauth.NewDatastore(context.Background(), project, "spotci-mcp-auth")
	if err != nil {
		log.Fatal("MCP authorization database unavailable")
	}
	api, err := jobclient.NewController(controller, func(ctx context.Context) (string, error) { return metadataToken(ctx, controller) })
	if err != nil {
		log.Fatal(err)
	}
	provider, err := gcpremoteauth.GoogleProvider(origin, creds.Web.ClientID, creds.Web.ClientSecret)
	if err != nil {
		log.Fatal(err)
	}
	server, err := remoteauth.NewWithProvider(remoteauth.Config{Origin: origin, Project: project, AllowedEmail: os.Getenv("MCP_ALLOWED_EMAIL"), OperatorEmail: os.Getenv("SPOTCI_OPERATOR_EMAIL")}, store, provider,
		mcp.RemoteHandler(api, project, console, origin))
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

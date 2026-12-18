package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/q32llc/spotci/internal/contract"
	"github.com/q32llc/spotci/internal/jobclient"
	"github.com/q32llc/spotci/internal/view"
	"google.golang.org/api/idtoken"
)

func main() {
	controller := os.Getenv("CONTROLLER_URL")
	audience := os.Getenv("IAP_AUDIENCE")
	if controller == "" || audience == "" {
		log.Fatal("CONTROLLER_URL and IAP_AUDIENCE are required")
	}
	token := func(ctx context.Context) (string, error) { return metadataToken(ctx, controller) }
	api, err := jobclient.NewController(controller, token)
	if err != nil {
		log.Fatal(err)
	}
	validator, err := idtoken.NewValidator(context.Background())
	if err != nil {
		log.Fatal(err)
	}
	auth := func(r *http.Request) (string, error) {
		raw := r.Header.Get("X-Goog-IAP-JWT-Assertion")
		if raw == "" {
			return "", errors.New("missing IAP assertion")
		}
		payload, err := validator.Validate(r.Context(), raw, audience)
		if err != nil || payload.Issuer != "https://cloud.google.com/iap" {
			return "", errors.New("invalid IAP assertion")
		}
		email, ok := payload.Claims["email"].(string)
		if !ok || email == "" || payload.Subject == "" {
			return "", errors.New("missing IAP identity")
		}
		return email, nil
	}
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	operatorEmail := os.Getenv("SPOTCI_OPERATOR_EMAIL")
	role := func(account string) string {
		if contract.EmailAllowed(operatorEmail, account) {
			return "operator"
		}
		return "viewer"
	}
	clientFor := func(account string) *jobclient.Client {
		scope := "spotci.read"
		if role(account) == "operator" {
			scope += " spotci.write"
		}
		return api.ForActor(account, scope)
	}
	access := view.OperatorAccess{
		Role: role,
		Read: func(ctx context.Context, account, path string, q url.Values) (map[string]any, error) {
			return clientFor(account).Read(ctx, path, q)
		},
		Write: func(ctx context.Context, account, path string, body any) (map[string]any, error) {
			return clientFor(account).Write(ctx, path, body)
		},
	}
	srv := &http.Server{Addr: ":" + port, Handler: view.NewOperatorOperations(api.Get, api.Read, auth, os.Getenv("PROJECT_ID"), os.Getenv("CONSOLE_URL"), os.Getenv("MCP_URL"), access), ReadHeaderTimeout: 5 * time.Second}
	log.Printf("SpotCI console listening on port %s", port)
	log.Fatal(srv.ListenAndServe())
}

func metadataToken(ctx context.Context, audience string) (string, error) {
	endpoint := "http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/identity?audience=" + url.QueryEscape(audience)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Metadata-Flavor", "Google")
	client := &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("controller identity unavailable: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "", errors.New("controller identity unavailable")
	}
	token, err := io.ReadAll(io.LimitReader(res.Body, 16<<10))
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(token)), nil
}

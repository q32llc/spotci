// Command gateway serves the AWS browser console and remote MCP on Lambda.
package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/aws/aws-lambda-go/lambda"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/q32llc/spotci/internal/consoleauth"
	"github.com/q32llc/spotci/internal/contract"
	"github.com/q32llc/spotci/internal/jobclient"
	"github.com/q32llc/spotci/internal/mcp"
	awsidentity "github.com/q32llc/spotci/internal/providers/aws/identity"
	awsoidc "github.com/q32llc/spotci/internal/providers/aws/oidc"
	"github.com/q32llc/spotci/internal/providers/aws/runtime"
	awsstate "github.com/q32llc/spotci/internal/providers/aws/state"
	"github.com/q32llc/spotci/internal/remoteauth"
	"github.com/q32llc/spotci/internal/view"
)

func main() {
	ctx := context.Background()
	handler, err := newGateway(ctx)
	if err != nil {
		log.Fatal(err)
	}
	lambda.Start(handler.Handle)
}

func newGateway(ctx context.Context) (runtime.Runtime, error) {
	origin, controller, project, pool := os.Getenv("CONSOLE_URL"), os.Getenv("CONTROLLER_URL"), os.Getenv("PROJECT_ID"), os.Getenv("POOL_NAME")
	table, apiID := os.Getenv("SPOTCI_AWS_STATE_TABLE"), os.Getenv("SPOTCI_AWS_API_ID")
	issuer, domain, clientID := os.Getenv("COGNITO_ISSUER"), os.Getenv("COGNITO_DOMAIN"), os.Getenv("COGNITO_CLIENT_ID")
	operator, allowed := os.Getenv("SPOTCI_OPERATOR_EMAIL"), os.Getenv("MCP_ALLOWED_EMAIL")
	if origin == "" || controller == "" || project == "" || pool == "" || table == "" || apiID == "" || issuer == "" || domain == "" || clientID == "" || operator == "" || allowed == "" {
		return runtime.Runtime{}, fmt.Errorf("AWS gateway installation configuration is incomplete")
	}
	cloud, err := awsconfig.LoadDefaultConfig(ctx)
	if err != nil {
		return runtime.Runtime{}, err
	}
	api, err := jobclient.NewSigned(controller, awsidentity.NewSigner(cloud.Credentials, cloud.Region))
	if err != nil {
		return runtime.Runtime{}, err
	}
	store := awsstate.New(dynamodb.NewFromConfig(cloud), table, pool+"/auth")
	consoleProvider, err := awsoidc.New(ctx, issuer, domain, clientID, origin, "/console/oauth/callback")
	if err != nil {
		return runtime.Runtime{}, err
	}
	login, err := consoleauth.New(origin, allowed, operator, consoleProvider, store)
	if err != nil {
		return runtime.Runtime{}, err
	}
	mcpProvider, err := awsoidc.New(ctx, issuer, domain, clientID, origin, "/oauth/provider/callback")
	if err != nil {
		return runtime.Runtime{}, err
	}
	remote, err := remoteauth.NewWithProvider(remoteauth.Config{Origin: origin, Project: project, AllowedEmail: allowed, OperatorEmail: operator}, remoteauth.NewRecordStore(store), mcpProvider, mcp.RemoteHandler(api, project, origin, origin))
	if err != nil {
		return runtime.Runtime{}, err
	}
	role := func(email string) string {
		if contract.EmailAllowed(operator, email) {
			return "operator"
		}
		return "viewer"
	}
	clientFor := func(email string) *jobclient.Client {
		scope := remoteauth.Scope
		if role(email) == "operator" {
			scope += " " + remoteauth.WriteScope
		}
		return api.ForActor(email, scope)
	}
	command := "spotci mcp serve --stdio --provider aws --url " + controller + " --aws-region " + cloud.Region
	if arn := os.Getenv("SPOTCI_AWS_OPERATOR_ROLE"); arn != "" {
		command += " --aws-role " + arn
	}
	access := view.OperatorAccess{Role: role, LocalCommand: command,
		Read: func(ctx context.Context, email, path string, q url.Values) (map[string]any, error) {
			return clientFor(email).Read(ctx, path, q)
		},
		Write: func(ctx context.Context, email, path string, body any) (map[string]any, error) {
			return clientFor(email).Write(ctx, path, body)
		},
	}
	console := login.Handler(view.NewOperatorOperations(api.Get, api.Read, login.Authenticate, project, origin, origin+"/mcp", access))
	agent := remote.Handler()
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/health":
			w.Write([]byte("ok\n"))
		case r.URL.Path == "/mcp" || strings.HasPrefix(r.URL.Path, "/oauth/") || strings.HasPrefix(r.URL.Path, "/.well-known/"):
			agent.ServeHTTP(w, r)
		default:
			console.ServeHTTP(w, r)
		}
	})
	return runtime.Runtime{Gateway: runtime.Gateway{Origin: origin, APIID: apiID, Handler: handler}}, nil
}

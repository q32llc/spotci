package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/q32llc/spotci/internal/jobclient"
)

const usage = `SpotCI job lookup

Usage:
  spotci auth login --client-id-file PATH [--auth-file PATH] [--url URL]
  spotci jobs get <GitHub job ID> [--json] [--url URL] [--account EMAIL]
  spotci mcp serve --stdio [--url URL] [--account EMAIL]

SPOTCI_URL sets the installation origin. Sign in once with spotci auth login.
SPOTCI_AUTH_FILE selects the local credentials. SPOTCI_ID_TOKEN overrides
the stored identity for one command. Without stored credentials, use gcloud.
SPOTCI_GCLOUD selects the gcloud executable, e.g. gcloud-erik.
`

type config struct {
	url, account, authFile string
	json, stdio            bool
}

func main() {
	if err := run(os.Args[1:], os.Stdout, os.Stdin); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string, out io.Writer, in io.Reader) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		fmt.Fprint(out, usage)
		return nil
	}
	if len(args) < 2 {
		return errors.New(usage)
	}
	if args[0] == "auth" && args[1] == "login" {
		return login(args[2:], os.Stderr)
	}
	job := args[0] == "jobs" && (args[1] == "get" || args[1] == "explain")
	mcp := args[0] == "mcp" && args[1] == "serve"
	if !job && !mcp {
		return errors.New(usage)
	}
	rest := args[2:]
	var id int64
	if job {
		if len(rest) == 0 {
			return errors.New("a GitHub job ID is required")
		}
		var err error
		id, err = strconv.ParseInt(rest[0], 10, 64)
		if err != nil || id <= 0 {
			return errors.New("job ID must be positive")
		}
		rest = rest[1:]
	}
	var cfg config
	flags := flag.NewFlagSet("spotci", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.StringVar(&cfg.url, "url", os.Getenv("SPOTCI_URL"), "installation URL")
	flags.StringVar(&cfg.account, "account", os.Getenv("SPOTCI_ACCOUNT"), "gcloud identity")
	flags.StringVar(&cfg.authFile, "auth-file", os.Getenv("SPOTCI_AUTH_FILE"), "local operator credentials")
	flags.BoolVar(&cfg.json, "json", false, "JSON output")
	flags.BoolVar(&cfg.stdio, "stdio", false, "stdio MCP")
	if err := flags.Parse(rest); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("unexpected arguments")
	}
	api, err := jobclient.New(cfg.url, cfg.token)
	if err != nil {
		return err
	}
	if mcp {
		if !cfg.stdio {
			return errors.New("use --stdio for the local MCP server")
		}
		return serveMCP(in, out, api)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	value, err := api.Get(ctx, id)
	if err != nil {
		return err
	}
	if cfg.json {
		return json.NewEncoder(out).Encode(value)
	}
	fmt.Fprintf(out, "%s · %s · job %d\n%s", value.Repository, value.Name, value.ID, value.Status)
	if value.Conclusion != "" {
		fmt.Fprintf(out, " (%s)", value.Conclusion)
	}
	fmt.Fprintf(out, "\n%s\n", api.Link(id))
	for _, e := range value.Events {
		fmt.Fprintf(out, "%s  %s  %s\n", e.At.UTC().Format(time.RFC3339), e.Kind, e.Detail)
	}
	return nil
}

func (c config) token(ctx context.Context) (string, error) {
	if token := strings.TrimSpace(os.Getenv("SPOTCI_ID_TOKEN")); token != "" {
		return token, nil
	}
	path := c.authFile
	if path == "" {
		var err error
		path, err = defaultAuthFile()
		if err != nil {
			return "", err
		}
	}
	creds, err := readCredential(path)
	if err == nil {
		if creds.InstallationURL != "" && creds.InstallationURL != strings.TrimRight(c.url, "/") {
			return "", errors.New("saved operator credentials belong to a different SpotCI installation; choose the correct auth file")
		}
		if c.account != "" && !strings.EqualFold(c.account, creds.Email) {
			return "", errors.New("saved operator identity differs from the selected account; run spotci auth login or use the correct auth file")
		}
		return refreshOperator(ctx, path, creds)
	}
	if !errors.Is(err, os.ErrNotExist) || c.authFile != "" {
		return "", fmt.Errorf("operator credentials unavailable: %w", err)
	}
	gcloud := os.Getenv("SPOTCI_GCLOUD")
	if gcloud == "" {
		gcloud = "gcloud"
	}
	args := []string{"auth", "print-identity-token", "--quiet"}
	if c.account != "" {
		args = append(args, "--account="+c.account)
	}
	out, err := exec.CommandContext(ctx, gcloud, args...).Output()
	if err != nil {
		return "", errors.New("Google identity unavailable; run spotci auth login, sign in with gcloud, or supply an IAP-compatible SPOTCI_ID_TOKEN")
	}
	return strings.TrimSpace(string(out)), nil
}

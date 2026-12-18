package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/q32llc/spotci/internal/jobclient"
)

const usage = `SpotCI operations

Usage:
  spotci auth login --client-id-file PATH [--auth-file PATH] [--url URL]
  spotci jobs get <GitHub job ID> [--json] [--url URL] [--account EMAIL]
  spotci whoami | doctor | fleet [--profile NAME] [--json]
  spotci jobs list [--repository REPO] [--status STATUS] [--cursor CURSOR]
  spotci jobs explain [JOB_ID] [--json]
  spotci runners list | pools list
  spotci mcp serve --stdio [--profile NAME] [--url URL] [--account EMAIL]

SPOTCI_URL sets the installation origin. Sign in once with spotci auth login.
SPOTCI_AUTH_FILE selects the local credentials. SPOTCI_ID_TOKEN overrides
the stored identity for one command. Without stored credentials, use gcloud.
SPOTCI_GCLOUD selects the gcloud executable, e.g. gcloud-erik.
`

type config struct {
	url, account, authFile, profile string
	json, stdio                     bool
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
	if len(args) >= 2 && args[0] == "auth" && args[1] == "login" {
		return login(args[2:], os.Stderr)
	}
	path := ""
	rest := args[1:]
	var id int64
	var explain, mcp bool
	switch args[0] {
	case "whoami", "doctor", "fleet":
		path = "/v1/" + args[0]
	case "jobs", "runners", "pools", "mcp":
		if len(rest) == 0 {
			return errors.New(usage)
		}
		action := rest[0]
		rest = rest[1:]
		path = "/v1/" + args[0]
		switch action {
		case "list":
			if args[0] == "mcp" {
				return errors.New(usage)
			}
		case "get", "explain":
			explain = action == "explain" && args[0] == "jobs"
			if action == "explain" && !explain || args[0] == "mcp" {
				return errors.New(usage)
			}
			if len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
				if args[0] == "jobs" {
					var err error
					id, err = strconv.ParseInt(rest[0], 10, 64)
					if err != nil || id <= 0 {
						return errors.New("job ID must be positive")
					}
				}
				path += "/" + url.PathEscape(rest[0])
				rest = rest[1:]
			} else if !explain {
				return errors.New("an ID is required")
			}
			if explain && id > 0 {
				path += "/explain"
			}
		case "serve":
			if args[0] != "mcp" {
				return errors.New(usage)
			}
			mcp = true
		default:
			return errors.New(usage)
		}
	default:
		return errors.New(usage)
	}
	var cfg config
	flags := flag.NewFlagSet("spotci", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.StringVar(&cfg.url, "url", os.Getenv("SPOTCI_URL"), "installation URL")
	flags.StringVar(&cfg.account, "account", os.Getenv("SPOTCI_ACCOUNT"), "gcloud identity")
	flags.StringVar(&cfg.authFile, "auth-file", os.Getenv("SPOTCI_AUTH_FILE"), "local operator credentials")
	flags.StringVar(&cfg.profile, "profile", os.Getenv("SPOTCI_PROFILE"), "installation profile")
	query := url.Values{}
	filters := map[string]*string{}
	for _, name := range []string{"repository", "run_id", "attempt", "status", "pool", "limit", "cursor"} {
		filters[name] = flags.String(strings.ReplaceAll(name, "_", "-"), "", "filter")
	}
	flags.BoolVar(&cfg.json, "json", false, "JSON output")
	flags.BoolVar(&cfg.stdio, "stdio", false, "stdio MCP")
	if err := flags.Parse(rest); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("unexpected arguments")
	}
	for name, value := range filters {
		if *value != "" {
			query.Set(name, *value)
		}
	}
	if err := cfg.loadProfile(); err != nil {
		return err
	}
	api, err := jobclient.New(cfg.url, cfg.token)
	if err != nil {
		return err
	}
	api.ExpectAccount(cfg.account)
	if mcp {
		if !cfg.stdio {
			return errors.New("use --stdio for the local MCP server")
		}
		return serveMCP(in, out, api)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if id == 0 || explain {
		if explain && id == 0 {
			fleet, err := api.Read(ctx, "/v1/fleet", nil)
			if err != nil {
				return err
			}
			job, ok := fleet["oldest_waiting"].(map[string]any)
			if !ok {
				fmt.Fprintln(out, "No queued jobs observed.")
				return nil
			}
			path = "/v1/jobs/" + fmt.Sprint(job["id"]) + "/explain"
		}
		value, err := api.Read(ctx, path, query)
		if err != nil {
			return err
		}
		if cfg.account != "" && path == "/v1/whoami" && !strings.EqualFold(fmt.Sprint(value["account"]), cfg.account) {
			return fmt.Errorf("selected account %s differs from authenticated account %s", cfg.account, value["account"])
		}
		encoder := json.NewEncoder(out)
		if !cfg.json {
			encoder.SetIndent("", "  ")
		}
		return encoder.Encode(value)
	}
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
	if value.Execution != nil {
		fmt.Fprintf(out, "Executor: %s — %s\n", value.Execution.Mode, value.Execution.Reason)
		if value.Execution.DurationMillis > 0 {
			fmt.Fprintf(out, "Duration: %d ms · Peak memory: %d MiB · Estimated cost: %d micro-USD\n", value.Execution.DurationMillis, value.Execution.PeakMemoryMiB, value.Execution.EstimatedCostMicros)
		}
	}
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
	if c.profile != "" && path == "" {
		return c.gcloudToken(ctx)
	}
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
	return c.gcloudToken(ctx)
}

func (c config) gcloudToken(ctx context.Context) (string, error) {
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

func (c *config) loadProfile() error {
	if c.profile == "" {
		return nil
	}
	if filepath.Base(c.profile) != c.profile || c.profile == "." || c.profile == ".." {
		return errors.New("invalid profile name")
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return err
	}
	path := filepath.Join(dir, "spotci", "profiles", c.profile+".json")
	raw, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("profile %s unavailable: %w", c.profile, err)
	}
	var p struct {
		URL      string `json:"url"`
		Account  string `json:"account"`
		AuthFile string `json:"auth_file"`
	}
	if json.Unmarshal(raw, &p) != nil || p.URL == "" || p.Account == "" {
		return errors.New("profile requires url and account")
	}
	if c.url != "" && strings.TrimRight(c.url, "/") != strings.TrimRight(p.URL, "/") {
		return fmt.Errorf("profile URL %s conflicts with selected URL %s", p.URL, c.url)
	}
	if c.account != "" && !strings.EqualFold(c.account, p.Account) {
		return fmt.Errorf("profile account %s conflicts with selected account %s", p.Account, c.account)
	}
	c.url = p.URL
	c.account = p.Account
	if c.authFile == "" {
		c.authFile = p.AuthFile
	}
	return nil
}

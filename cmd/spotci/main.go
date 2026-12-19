package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"github.com/q32llc/spotci/internal/contract"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const usage = `SpotCI operations

Usage:
  spotci install|upgrade|rollback|uninstall --provider aws --config PATH [--apply]
  spotci auth login --client-id-file PATH [--auth-file PATH] [--url URL]
  spotci jobs get <GitHub job ID> [--json] [--url URL] [--account EMAIL]
  spotci whoami | doctor | fleet [--profile NAME] [--json]
  spotci jobs list [--repository REPO] [--status STATUS] [--cursor CURSOR]
  spotci jobs explain [JOB_ID] [--json]
  spotci jobs sizing JOB_ID [--json]
  spotci runners list | pools list
  spotci diagnostics collect | inspect | regenerate
  spotci costs template --provider aws --region REGION
  spotci costs report --input PATH [--json]
  spotci operations preview KIND TARGET [--limit N --duration-seconds N] [--generation N] [--size SIZE_ID]
  spotci operations commit INTENT --idempotency-key KEY --confirm
  spotci operations get ID | audit list
  spotci mcp serve --stdio [--profile NAME] [--url URL] [--account EMAIL]

SPOTCI_URL sets the installation origin. Sign in once with spotci auth login.
SPOTCI_AUTH_FILE selects the local credentials. SPOTCI_ID_TOKEN overrides
the stored identity for one command. Without stored credentials, use gcloud.
SPOTCI_GCLOUD selects the gcloud executable.
AWS installations use --provider aws, --aws-profile, --aws-role and --aws-region.
`

type config struct {
	url, account, authFile, profile          string
	provider, awsProfile, awsRole, awsRegion string
	json, stdio                              bool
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
	if args[0] == "costs" {
		return costCommand(args[1:], out, in)
	}
	if args[0] == "diagnostics" {
		return diagnosticCommand(args[1:], out)
	}
	switch args[0] {
	case "install", "upgrade", "rollback", "uninstall":
		return installationCommand(args[0], args[1:], out, in)
	}
	path := ""
	rest := args[1:]
	var id int64
	var explain, showSizing, mcp bool
	var writeBody map[string]any
	var kind, target string
	switch args[0] {
	case "whoami", "doctor", "fleet":
		path = "/v1/" + args[0]
	case "audit":
		if len(rest) == 0 || rest[0] != "list" {
			return errors.New(usage)
		}
		path = contract.AuditPath
		rest = rest[1:]
	case "operations":
		if len(rest) < 2 {
			return errors.New(usage)
		}
		action := rest[0]
		switch action {
		case "preview":
			if len(rest) < 3 {
				return errors.New(usage)
			}
			kind, target = rest[1], rest[2]
			writeBody = map[string]any{"kind": kind, "target": target}
			path = contract.OperationPreviewPath
			rest = rest[3:]
		case "commit":
			writeBody = map[string]any{"intent_id": rest[1]}
			path = contract.OperationCommitPath
			rest = rest[2:]
		case "get":
			path = contract.OperationsPath + url.PathEscape(rest[1])
			rest = rest[2:]
		default:
			return errors.New(usage)
		}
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
		case "get", "explain", "sizing":
			showSizing = action == "sizing" && args[0] == "jobs"
			explain = action == "explain" && args[0] == "jobs"
			if action == "explain" && !explain || action == "sizing" && !showSizing || args[0] == "mcp" {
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
			} else if showSizing {
				path += "/sizing"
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
	flags.StringVar(&cfg.provider, "provider", os.Getenv("SPOTCI_PROVIDER"), "installation provider")
	flags.StringVar(&cfg.awsProfile, "aws-profile", os.Getenv("AWS_PROFILE"), "AWS credential profile")
	flags.StringVar(&cfg.awsRole, "aws-role", os.Getenv("SPOTCI_AWS_OPERATOR_ROLE"), "AWS operator role")
	flags.StringVar(&cfg.awsRegion, "aws-region", os.Getenv("AWS_REGION"), "AWS API region")
	flags.StringVar(&cfg.url, "url", os.Getenv("SPOTCI_URL"), "installation URL")
	flags.StringVar(&cfg.account, "account", os.Getenv("SPOTCI_ACCOUNT"), "gcloud identity")
	flags.StringVar(&cfg.authFile, "auth-file", os.Getenv("SPOTCI_AUTH_FILE"), "local operator credentials")
	flags.StringVar(&cfg.profile, "profile", os.Getenv("SPOTCI_PROFILE"), "installation profile")
	query := url.Values{}
	filters := map[string]*string{}
	for _, name := range []string{"repository", "run_id", "attempt", "status", "pool", "limit", "cursor", "operation_id", "since", "until"} {
		filters[name] = flags.String(strings.ReplaceAll(name, "_", "-"), "", "filter")
	}
	duration := flags.Int("duration-seconds", 0, "temporary limit duration")
	generation := flags.Int64("generation", 0, "worker generation")
	size := flags.String("size", "", "configured worker size ID")
	key := flags.String("idempotency-key", "", "unique operation retry key")
	confirm := flags.Bool("confirm", false, "confirm a reviewed operation")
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
	api, err := cfg.api(context.Background())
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
	if writeBody != nil {
		switch path {
		case contract.OperationPreviewPath:
			switch kind {
			case contract.ScalePool:
				n, err := strconv.Atoi(*filters["limit"])
				if err != nil || n < 1 || *duration < 1 {
					return errors.New("scale_pool requires --limit and --duration-seconds")
				}
				writeBody["limit"], writeBody["duration_seconds"] = n, *duration
			case contract.DrainRunner, contract.StopSlot:
				if *generation < 1 {
					return errors.New("worker or slot operation requires --generation")
				}
				writeBody["generation"] = *generation
			case contract.PinSize, contract.UndoSize, contract.AutoSize:
				jobID, err := strconv.ParseInt(target, 10, 64)
				if err != nil || jobID < 1 {
					return errors.New("sizing operation target must be a positive job ID")
				}
				if kind == contract.PinSize {
					if *size == "" {
						return errors.New("pin_size requires --size")
					}
					writeBody["size"] = *size
				}
			case contract.PausePool, contract.ResumePool, contract.CancelRun:
			default:
				return errors.New("unknown operation kind")
			}
			if *confirm || *key != "" {
				return errors.New("preview requires no confirmation or idempotency key")
			}
		case contract.OperationCommitPath:
			if !*confirm || *key == "" {
				return errors.New("commit requires --confirm and --idempotency-key; review the preview first")
			}
			writeBody["confirm"], writeBody["idempotency_key"] = true, *key
		}
		value, err := api.Write(ctx, path, writeBody)
		if err != nil {
			return err
		}
		encoder := json.NewEncoder(out)
		if !cfg.json {
			encoder.SetIndent("", "  ")
		}
		return encoder.Encode(value)
	}
	if id == 0 || explain || showSizing {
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
		if showSizing && !cfg.json {
			return printSizing(out, value)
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
	if placement := value.Placement; placement != nil {
		fmt.Fprintf(out, "Location: %s (requested %s)\n", valueOrUnknown(placement.ActualLocation), valueOrUnknown(placement.RequestedLocation))
		if placement.Rule != "" {
			fmt.Fprintf(out, "Placement: %s — %s\n", placement.Rule, placement.Reason)
		}
		if len(placement.AllowedLocations) > 0 {
			fmt.Fprintf(out, "Allowed locations: %s\n", strings.Join(placement.AllowedLocations, ", "))
		}
	}
	if value.Outcome != "" {
		fmt.Fprintf(out, "Outcome: %s\n", value.Outcome)
	}
	if value.CancelRequested {
		fmt.Fprintln(out, "Intentional run cancellation requested.")
	}
	if recovery := value.Recovery; recovery != nil {
		message := recovery.Message
		if recovery.Status == "observed" && recovery.Attribution == nil {
			message = "Historical GitHub retry metadata recorded; execution attribution unavailable."
		}
		fmt.Fprintf(out, "Recovery: %s — %s\n", recovery.Status, message)
		if recovery.RetryAttempt > 0 {
			fmt.Fprintf(out, "Retry attempt %d\n", recovery.RetryAttempt)
			if a := recovery.Attribution; a != nil {
				fmt.Fprintf(out, "Execution attribution: %s\nExecuted again: %v\nCarried-forward results: %v\nExecution unconfirmed: %v\n",
					a.Status, a.ExecutedJobIDs, a.CarriedForwardJobIDs, a.UnresolvedJobIDs)
			} else if len(recovery.RerunJobIDs) > 0 {
				fmt.Fprintf(out, "GitHub attempt metadata (execution unconfirmed): %v\n", recovery.RerunJobIDs)
			}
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

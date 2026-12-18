package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"time"

	"github.com/q32llc/spotci/internal/contract"
	"github.com/q32llc/spotci/internal/diagnostics"
	"github.com/q32llc/spotci/internal/jobclient"
)

type exclusions []string

func (e *exclusions) String() string         { return fmt.Sprint([]string(*e)) }
func (e *exclusions) Set(value string) error { *e = append(*e, value); return nil }

type diagnosticAPI struct{ api *jobclient.Client }

func (a diagnosticAPI) ReadJob(ctx context.Context, scope diagnostics.Scope) (contract.Job, error) {
	// The whoami response binds the authenticated installation to the explicit
	// project and installation ID before reading any job.
	identity, err := a.api.Read(ctx, "/v1/whoami", nil)
	if err != nil {
		return contract.Job{}, errors.New("could not identify selected installation")
	}
	installation, ok := identity["installation_id"].(json.Number)
	installationID, parseErr := installation.Int64()
	if !ok || parseErr != nil || installationID != scope.InstallationID || identity["project"] != scope.Project || scope.Pool != "spotci-workers" {
		return contract.Job{}, errors.New("API installation does not match selected project and installation ID")
	}
	return a.api.Get(ctx, scope.JobID)
}

func diagnosticCommand(args []string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New("use diagnostics collect, inspect or regenerate")
	}
	command := args[0]
	flags := flag.NewFlagSet("diagnostics "+command, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	archive := flags.String("archive", "", "existing diagnostic archive")
	destination := flags.String("output", "", "new local ZIP archive")
	var excluded exclusions
	flags.Var(&excluded, "exclude", "exclude a file by archive path; repeat as needed")
	scope := diagnostics.Scope{}
	flags.StringVar(&scope.Project, "project", "", "explicit Google Cloud project")
	flags.Int64Var(&scope.InstallationID, "installation-id", 0, "explicit GitHub installation ID")
	flags.StringVar(&scope.Repository, "repository", "", "selected owner/repository")
	flags.StringVar(&scope.Pool, "pool", "spotci-workers", "installation pool")
	flags.Int64Var(&scope.JobID, "job", 0, "selected job ID")
	since := flags.String("since", "", "beginning of RFC3339 time interval")
	until := flags.String("until", "", "end of RFC3339 time interval")
	source := flags.String("source", "datastore", "datastore or api")
	cfg := config{}
	flags.StringVar(&cfg.url, "url", "", "explicit installation origin")
	flags.StringVar(&cfg.account, "account", "", "Google identity")
	flags.StringVar(&cfg.authFile, "auth-file", "", "operator credentials file")
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("unexpected diagnostic arguments")
	}
	var result diagnostics.Inspection
	var err error
	switch command {
	case "inspect":
		if *archive == "" {
			return errors.New("--archive is required")
		}
		result, err = diagnostics.Inspect(*archive)
	case "regenerate":
		if *archive == "" || *destination == "" || len(excluded) == 0 {
			return errors.New("--archive, --output and --exclude are required")
		}
		result, err = diagnostics.Regenerate(*archive, *destination, excluded)
	case "collect":
		if *destination == "" {
			return errors.New("--output is required")
		}
		scope.Since, err = time.Parse(time.RFC3339, *since)
		if err != nil {
			return errors.New("--since must be an RFC3339 time")
		}
		scope.Until, err = time.Parse(time.RFC3339, *until)
		if err != nil {
			return errors.New("--until must be an RFC3339 time")
		}
		var reader diagnostics.Reader = diagnostics.DatastoreReader{}
		if *source == "datastore" && (cfg.account != "" || cfg.authFile != "" || cfg.url != "") {
			return errors.New("datastore diagnostics use Google Application Default Credentials; API identity flags require --source api")
		}
		if *source == "api" {
			api, err := jobclient.New(cfg.url, cfg.token)
			if err != nil {
				return err
			}
			api.ExpectAccount(cfg.account)
			reader = diagnosticAPI{api: api}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		result, err = diagnostics.Collect(ctx, reader, scope, *source, *destination, excluded)
	default:
		return errors.New("use diagnostics collect, inspect or regenerate")
	}
	if err != nil {
		return err
	}
	encoder := json.NewEncoder(out)
	encoder.SetIndent("", "  ")
	return encoder.Encode(result)
}

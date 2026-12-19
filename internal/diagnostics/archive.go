// Package diagnostics writes customer-owned, scoped diagnostic archives.
package diagnostics

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/q32llc/spotci/internal/contract"
)

const maxArchive = 4 << 20
const maxEntry = 2 << 20

var projectPattern = regexp.MustCompile(`^[a-z][a-z0-9-]{4,28}[a-z0-9]$`)
var repoPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
var poolPattern = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)
var awsAccountPattern = regexp.MustCompile(`^[0-9]{12}$`)
var awsInstancePattern = regexp.MustCompile(`^i-(?:[0-9a-f]{8}|[0-9a-f]{17})$`)
var numericPattern = regexp.MustCompile(`^[0-9]{1,25}$`)

type Scope struct {
	Provider       string    `json:"provider,omitempty"`
	Project        string    `json:"project"`
	InstallationID int64     `json:"installation_id"`
	Repository     string    `json:"repository"`
	Pool           string    `json:"pool"`
	JobID          int64     `json:"job_id"`
	Since          time.Time `json:"since"`
	Until          time.Time `json:"until"`
}

func (s Scope) validate() error {
	accountValid := projectPattern.MatchString(s.Project)
	if s.Provider == "aws" {
		accountValid = awsAccountPattern.MatchString(s.Project)
	} else if s.Provider != "" && s.Provider != "gcp" {
		return errors.New("unsupported diagnostic provider")
	}
	if !accountValid || !repoPattern.MatchString(s.Repository) || len(s.Repository) > 200 ||
		!poolPattern.MatchString(s.Pool) || s.InstallationID <= 0 || s.JobID <= 0 {
		return errors.New("explicit project, installation ID, repository, pool and job ID required")
	}
	if s.Since.IsZero() || s.Until.IsZero() || !s.Since.Before(s.Until) || s.Until.Sub(s.Since) > 7*24*time.Hour {
		return errors.New("specify a diagnostic time range of at most seven days")
	}
	return nil
}

type File struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Size   int    `json:"size"`
}

type Manifest struct {
	SchemaVersion int       `json:"schema_version"`
	CreatedAt     time.Time `json:"created_at"`
	Scope         Scope     `json:"scope"`
	Source        string    `json:"source"`
	Files         []File    `json:"files"`
}

type Inspection struct {
	SHA256   string                     `json:"sha256"`
	Manifest Manifest                   `json:"manifest"`
	Files    map[string]json.RawMessage `json:"files"`
}

type Reader interface {
	ReadJob(context.Context, Scope) (contract.Job, error)
}

type jobRecord struct {
	ID         int64  `json:"id"`
	RunID      int64  `json:"run_id"`
	Attempt    int    `json:"attempt"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion,omitempty"`
	InstanceID string `json:"instance_id,omitempty"`
	RunnerID   int64  `json:"runner_id,omitempty"`
	Generation int64  `json:"generation,omitempty"`
}

func known(value string, values ...string) string {
	for _, candidate := range values {
		if value == candidate {
			return value
		}
	}
	return "unknown"
}

func safeTimeline(events []contract.Event, scope Scope) []contract.Event {
	result := []contract.Event{}
	for _, event := range events {
		if event.At.Before(scope.Since) || event.At.After(scope.Until) {
			continue
		}
		kind := known(event.Kind, "queued", "capacity_requested", "booting", "registration_requested", "registered", "running", "finished", "worker_exit", "retirement_requested", "retired", "loss_unknown", "retry_scheduled", "interrupted", "recovered", "canceled", "recovery_requested", "recovery_failed", "infrastructure_lost", "worker_missing", "worker_lost", "worker_interrupted", "recovery_waiting", "recovery_observed", "recovery_suppressed", "recovery_uncertain", "recovery_expired", "cancellation_requested", "sizing_selected", "sizing_assignment_changed", "sizing_decision", "prewarm_promoted", "prewarm_booted", "preferred_location", "preferred_location_recovered", "regional_failover", "allowed_locations_unavailable", "capacity_exhausted", "regional_capacity_recovered", "placement_assignment_changed", "executor_selected", "container_reserved", "executor_fallback", "executor_scope_mismatch")
		source := known(event.Source, "github", "controller", "worker", "scheduler", "operator")
		switch event.Source {
		case "github webhook", "github API", "github webhook reported time", "github API reported time":
			source = "github"
		case "provider":
			source = "controller"
		}
		// Text fields can contain arbitrary job inputs and credentials. Preserve
		// only known lifecycle semantics and times; never export raw detail.
		result = append(result, contract.Event{Kind: kind, At: event.At.UTC(), Source: source})
		if len(result) >= 1000 {
			break
		}
	}
	return result
}

func jsonBytes(value any) ([]byte, error) { return json.MarshalIndent(value, "", "  ") }

func validSource(scope Scope, source string) bool {
	if source == "api" {
		return true
	}
	if scope.Provider == "aws" {
		return source == "dynamodb"
	}
	return source == "datastore"
}

func Collect(ctx context.Context, reader Reader, scope Scope, source, destination string, exclusions []string) (Inspection, error) {
	if err := scope.validate(); err != nil {
		return Inspection{}, err
	}
	if !validSource(scope, source) {
		return Inspection{}, errors.New("invalid diagnostic source")
	}
	job, err := reader.ReadJob(ctx, scope)
	if err != nil {
		return Inspection{}, err
	}
	if job.ID != scope.JobID || job.InstallationID != scope.InstallationID || !strings.EqualFold(job.Repository, scope.Repository) {
		return Inspection{}, errors.New("observed job does not match selected scope")
	}
	timeline := safeTimeline(job.Events, scope)
	if len(timeline) == 0 {
		return Inspection{}, errors.New("no lifecycle events in selected time range")
	}
	summary := jobRecord{ID: job.ID, RunID: job.RunID, Attempt: job.Attempt,
		Status:     known(job.Status, "queued", "in_progress", "completed", "waiting", "requested", "pending"),
		Conclusion: known(job.Conclusion, "", "success", "failure", "cancelled", "skipped", "timed_out", "action_required", "neutral", "stale", "startup_failure"),
		RunnerID:   job.RunnerID, Generation: job.Generation}
	if (scope.Provider == "aws" && awsInstancePattern.MatchString(job.InstanceID)) || (scope.Provider != "aws" && numericPattern.MatchString(job.InstanceID)) {
		summary.InstanceID = job.InstanceID
	}
	jobData, err := jsonBytes(summary)
	if err != nil {
		return Inspection{}, err
	}
	eventData, err := jsonBytes(timeline)
	if err != nil {
		return Inspection{}, err
	}
	manifest := Manifest{SchemaVersion: 1, CreatedAt: time.Now().UTC(), Scope: scope, Source: source}
	entries := map[string][]byte{"job.json": jobData, "timeline.json": eventData}
	if err = exclude(entries, exclusions); err != nil {
		return Inspection{}, err
	}
	return writeArchive(destination, manifest, entries)
}

func checksum(data []byte) string { sum := sha256.Sum256(data); return hex.EncodeToString(sum[:]) }

func exclude(entries map[string][]byte, exclusions []string) error {
	for _, name := range exclusions {
		if _, ok := entries[name]; !ok {
			return fmt.Errorf("unknown diagnostic file %q", name)
		}
		delete(entries, name)
	}
	if len(entries) == 0 {
		return errors.New("select at least one diagnostic file")
	}
	return nil
}

func writeArchive(destination string, manifest Manifest, entries map[string][]byte) (Inspection, error) {
	names := make([]string, 0, len(entries))
	for name := range entries {
		names = append(names, name)
	}
	sort.Strings(names)
	manifest.Files = []File{}
	for _, name := range names {
		data := entries[name]
		manifest.Files = append(manifest.Files, File{Path: name, SHA256: checksum(data), Size: len(data)})
	}
	raw, err := jsonBytes(manifest)
	if err != nil {
		return Inspection{}, err
	}
	var buffer bytes.Buffer
	archive := zip.NewWriter(&buffer)
	write := func(name string, data []byte) error {
		writer, err := archive.Create(name)
		if err != nil {
			return err
		}
		_, err = writer.Write(data)
		return err
	}
	if err = write("manifest.json", raw); err != nil {
		return Inspection{}, err
	}
	for _, name := range names {
		if err = write(name, entries[name]); err != nil {
			return Inspection{}, err
		}
	}
	if err = archive.Close(); err != nil {
		return Inspection{}, err
	}
	data := buffer.Bytes()
	inspection, err := inspect(data)
	if err != nil {
		return Inspection{}, err
	}
	file, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return Inspection{}, err
	}
	defer file.Close()
	if _, err = file.Write(data); err != nil {
		os.Remove(destination)
		return Inspection{}, err
	}
	if err = file.Close(); err != nil {
		os.Remove(destination)
		return Inspection{}, err
	}
	return inspection, nil
}

func archiveBytes(path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, maxArchive+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxArchive {
		return nil, errors.New("diagnostic archive too large")
	}
	return raw, nil
}

func Inspect(path string) (Inspection, error) {
	raw, err := archiveBytes(path)
	if err != nil {
		return Inspection{}, err
	}
	return inspect(raw)
}

func inspect(raw []byte) (Inspection, error) {
	reader, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		return Inspection{}, err
	}
	entries := map[string]json.RawMessage{}
	for _, file := range reader.File {
		if file.Name != "manifest.json" && file.Name != "job.json" && file.Name != "timeline.json" {
			return Inspection{}, errors.New("unexpected archive member")
		}
		if _, ok := entries[file.Name]; ok || file.UncompressedSize64 > maxEntry || !file.Mode().IsRegular() {
			return Inspection{}, errors.New("invalid archive member")
		}
		input, err := file.Open()
		if err != nil {
			return Inspection{}, err
		}
		contents, err := io.ReadAll(io.LimitReader(input, maxEntry+1))
		input.Close()
		if err != nil || len(contents) > maxEntry || !json.Valid(contents) {
			return Inspection{}, errors.New("invalid diagnostic JSON")
		}
		entries[file.Name] = contents
	}
	var manifest Manifest
	if json.Unmarshal(entries["manifest.json"], &manifest) != nil || manifest.SchemaVersion != 1 || manifest.Scope.validate() != nil || !validSource(manifest.Scope, manifest.Source) || manifest.CreatedAt.IsZero() {
		return Inspection{}, errors.New("invalid diagnostic manifest")
	}
	delete(entries, "manifest.json")
	if len(entries) == 0 || len(entries) != len(manifest.Files) {
		return Inspection{}, errors.New("archive manifest differs from files")
	}
	seen := map[string]bool{}
	for _, file := range manifest.Files {
		data, found := entries[file.Path]
		if !found || seen[file.Path] || file.Size != len(data) || file.SHA256 != checksum(data) {
			return Inspection{}, errors.New("diagnostic file checksum mismatch")
		}
		seen[file.Path] = true
	}
	return Inspection{SHA256: checksum(raw), Manifest: manifest, Files: entries}, nil
}

func Regenerate(sourcePath, destination string, exclusions []string) (Inspection, error) {
	existing, err := Inspect(sourcePath)
	if err != nil {
		return Inspection{}, err
	}
	entries := map[string][]byte{}
	for path, contents := range existing.Files {
		entries[path] = contents
	}
	if err = exclude(entries, exclusions); err != nil {
		return Inspection{}, err
	}
	existing.Manifest.CreatedAt = time.Now().UTC()
	return writeArchive(destination, existing.Manifest, entries)
}

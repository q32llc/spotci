package diagnostics

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/q32llc/spotci/internal/contract"
)

type fixtureReader struct {
	selected Scope
	job      contract.Job
	calls    int
}

func (f *fixtureReader) ReadJob(_ context.Context, scope Scope) (contract.Job, error) {
	f.calls++
	if scope != f.selected {
		return contract.Job{}, errors.New("unexpected scope")
	}
	return f.job, nil
}

func TestArchiveExclusionScopeAndRedaction(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	scope := Scope{Project: "customer-project", InstallationID: 123, Repository: "customer/ci", Pool: "spotci-workers", JobID: 42, Since: now.Add(-time.Hour), Until: now}
	secret := "fixture-seeded-secret-123"
	job := contract.Job{ID: 42, InstallationID: 123, Repository: "customer/ci", RunID: 9, Name: secret, Ref: secret, SHA: secret,
		GitHubURL: "https://example.invalid/" + secret, RunnerName: secret, InstanceID: secret,
		Status: "completed", Conclusion: "failure", Events: []contract.Event{
			{Kind: "queued", Source: "github", At: now.Add(-10 * time.Minute), Detail: secret},
			{Kind: "running", Source: "worker", At: now.Add(-5 * time.Minute), Detail: secret},
			{Kind: secret, Source: secret, At: now.Add(-3 * time.Minute), Detail: secret},
			{Kind: "finished", Source: "github", At: now.Add(-2 * time.Hour), Detail: "out-of-scope"},
		}}
	selected := &fixtureReader{selected: scope, job: job}
	archive := filepath.Join(t.TempDir(), "original.zip")
	collected, err := Collect(context.Background(), selected, scope, "datastore", archive, nil)
	if err != nil {
		t.Fatal(err)
	}
	if selected.calls != 1 {
		t.Fatal("diagnostic collection made unscoped reads")
	}
	inspected, err := Inspect(archive)
	if err != nil {
		t.Fatal(err)
	}
	if inspected.SHA256 != collected.SHA256 || len(inspected.Files) != 2 {
		t.Fatal("invalid inspection")
	}
	raw, _ := json.Marshal(inspected)
	if bytes.Contains(raw, []byte(secret)) || bytes.Contains(raw, []byte("out-of-scope")) {
		t.Fatal("archive leaked seeded secret or unrelated event")
	}
	var events []contract.Event
	if err := json.Unmarshal(inspected.Files["timeline.json"], &events); err != nil || len(events) != 3 || events[0].Kind != "queued" || events[2].Kind != "unknown" {
		t.Fatal("unexpected redacted timeline")
	}
	file, err := os.Stat(archive)
	if err != nil || file.Mode().Perm() != 0600 {
		t.Fatal("diagnostic archive permissions are not private")
	}
	updated := filepath.Join(t.TempDir(), "revised.zip")
	regenerated, err := Regenerate(archive, updated, []string{"job.json"})
	if err != nil {
		t.Fatal(err)
	}
	if regenerated.SHA256 == inspected.SHA256 || len(regenerated.Files) != 1 || regenerated.Files["job.json"] != nil {
		t.Fatal("excluded file or previous checksum remained")
	}
	if _, err := Regenerate(updated, archive, []string{"timeline.json"}); err == nil {
		t.Fatal("empty archive or overwrite permitted")
	}
	wrongScope := scope
	wrongScope.InstallationID = 99
	selected.selected = wrongScope
	rejected := filepath.Join(t.TempDir(), "rejected.zip")
	if _, err := Collect(context.Background(), selected, wrongScope, "datastore", rejected, nil); err == nil {
		t.Fatal("accepted unrelated installation")
	}
	if _, err := os.Stat(rejected); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("failed collection wrote an archive")
	}
}

func TestArchiveModifiedBytesFailInspection(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fixture.zip")
	if err := os.WriteFile(path, []byte("modified archive bytes"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Inspect(path); err == nil {
		t.Fatal("modified archive accepted")
	}
}

func TestExecutorTimelineKindsAndRedaction(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	scope := Scope{Since: now.Add(-time.Minute), Until: now.Add(time.Minute)}
	kinds := []string{"executor_selected", "container_reserved", "executor_fallback", "executor_scope_mismatch", "cancellation_requested", "worker_lost"}
	events := make([]contract.Event, 0, len(kinds)+1)
	for _, kind := range kinds {
		events = append(events, contract.Event{Kind: kind, At: now, Source: "controller", Detail: "private JIT registration secret"})
	}
	events = append(events, contract.Event{Kind: "private JIT registration secret", At: now, Source: "private source"})
	safe := safeTimeline(events, scope)
	if len(safe) != len(events) {
		t.Fatalf("unexpected event count: %d", len(safe))
	}
	for i, kind := range kinds {
		if safe[i].Kind != kind || safe[i].Source != "controller" || safe[i].Detail != "" {
			t.Fatalf("unexpected sanitized event: %+v", safe[i])
		}
	}
	if last := safe[len(safe)-1]; last.Kind != "unknown" || last.Source != "unknown" {
		t.Fatalf("unknown event data retained: %+v", last)
	}
}

func TestAWSArchiveIncludesOnlyValidatedInstanceIdentity(t *testing.T) {
	now := time.Now().UTC()
	scope := Scope{Provider: "aws", Project: "123456789012", InstallationID: 123, Repository: "customer/ci", Pool: "aws-workers", JobID: 42, Since: now.Add(-time.Hour), Until: now}
	job := contract.Job{ID: 42, InstallationID: 123, Repository: "customer/ci", InstanceID: "i-0123456789abcdef0", Status: "completed", Conclusion: "success", Events: []contract.Event{{Kind: "queued", Source: "github", At: now.Add(-time.Minute)}}}
	reader := &fixtureReader{selected: scope, job: job}
	path := filepath.Join(t.TempDir(), "aws.zip")
	if _, err := Collect(context.Background(), reader, scope, "dynamodb", path, nil); err != nil {
		t.Fatal(err)
	}
	archive, err := Inspect(path)
	if err != nil || archive.Manifest.Scope.Provider != "aws" || !strings.Contains(string(archive.Files["job.json"]), "i-0123456789abcdef0") {
		t.Fatalf("invalid AWS diagnostic %v", err)
	}
	if _, err := Collect(context.Background(), reader, scope, "datastore", filepath.Join(t.TempDir(), "wrong.zip"), nil); err == nil {
		t.Fatal("AWS scope accepted GCP datastore source")
	}
}

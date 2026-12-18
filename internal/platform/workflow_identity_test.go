package platform

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/q32llc/spotci/internal/contract"
)

func TestWorkflowBlobIdentityPreservesComparableRevisions(t *testing.T) {
	a := contract.Job{Repository: "team/private", WorkflowID: 5, Name: "build (linux)", SHA: strings.Repeat("a", 40), WorkflowBlobSHA: strings.Repeat("b", 40)}
	b := a
	b.SHA = strings.Repeat("c", 40)
	key := func(job contract.Job) string {
		t.Helper()
		w, err := workloadFor(job)
		if err != nil {
			t.Fatal(err)
		}
		k, err := w.Key()
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	if key(a) != key(b) {
		t.Fatal("unchanged verified workflow reset sizing")
	}
	b.WorkflowBlobSHA = strings.Repeat("d", 40)
	if key(a) == key(b) {
		t.Fatal("different workflow definition merged")
	}
	b.WorkflowBlobSHA = a.WorkflowBlobSHA
	b.Name = "build (windows)"
	if key(a) == key(b) {
		t.Fatal("matrix variant merged")
	}
	a.WorkflowBlobSHA = ""
	b.WorkflowBlobSHA = ""
	b.Name = a.Name
	if key(a) == key(b) {
		t.Fatal("unverified commits merged")
	}
}

func TestWorkflowBlobUsesSeparateRepositoryScopedReadToken(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{AppID: "1", InstallationID: 2, Repository: "team/private"}
	ref, blob := strings.Repeat("a", 40), strings.Repeat("b", 40)
	calls := 0
	app := &GitHubApp{key: key, cfg: cfg}
	app.http = &http.Client{Transport: testTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		var body string
		switch calls {
		case 1:
			var scope struct {
				Repositories []string          `json:"repositories"`
				Permissions  map[string]string `json:"permissions"`
			}
			if req.Method != "POST" || json.NewDecoder(req.Body).Decode(&scope) != nil || len(scope.Repositories) != 1 || scope.Repositories[0] != "private" || len(scope.Permissions) != 1 || scope.Permissions["contents"] != "read" {
				t.Fatalf("optional token scope: %+v", scope)
			}
			body = fmt.Sprintf(`{"token":"contents-only","expires_at":%q}`, time.Now().Add(time.Hour).Format(time.RFC3339))
		case 2:
			if req.URL.Path != "/repos/team/private/contents/.github/workflows/build.yml" || req.URL.Query().Get("ref") != ref || req.Header.Get("Authorization") != "Bearer contents-only" {
				t.Fatalf("workflow lookup: %s", req.URL)
			}
			body = fmt.Sprintf(`{"path":".github/workflows/build.yml","type":"file","sha":%q,"content":"ignored-input"}`, blob)
		case 3:
			var scope struct {
				Permissions map[string]string `json:"permissions"`
			}
			if json.NewDecoder(req.Body).Decode(&scope) != nil || len(scope.Permissions) != 2 || scope.Permissions["actions"] != "read" || scope.Permissions["organization_self_hosted_runners"] != "write" {
				t.Fatalf("ordinary token widened: %+v", scope)
			}
			body = fmt.Sprintf(`{"token":"runtime-only","expires_at":%q}`, time.Now().Add(time.Hour).Format(time.RFC3339))
		default:
			t.Fatal("unexpected GitHub request")
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	if got, err := app.WorkflowBlob(context.Background(), ".github/workflows/build.yml@refs/heads/main", ref); err != nil || got != blob {
		t.Fatalf("blob %q: %v", got, err)
	}
	if got, err := app.access(context.Background()); err != nil || got != "runtime-only" {
		t.Fatalf("runtime token %q: %v", got, err)
	}
	if _, err := app.WorkflowBlob(context.Background(), ".github/workflows/../private", ref); err == nil || calls != 3 {
		t.Fatal("unscoped path lookup")
	}
}

func TestMissingContentsCapabilityDoesNotBlockRuntimeToken(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	app := &GitHubApp{key: key, cfg: Config{AppID: "1", InstallationID: 2, Repository: "team/private"}}
	calls := 0
	app.http = &http.Client{Transport: testTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		status, body := 403, `{}`
		if calls == 2 {
			status = 200
			body = fmt.Sprintf(`{"token":"runtime-only","expires_at":%q}`, time.Now().Add(time.Hour).Format(time.RFC3339))
		}
		return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	ref := strings.Repeat("a", 40)
	if _, err := app.WorkflowBlob(context.Background(), ".github/workflows/build.yml", ref); err == nil {
		t.Fatal("unexpected content permission")
	}
	if _, err := app.WorkflowBlob(context.Background(), ".github/workflows/build.yml", ref); err == nil || calls != 1 {
		t.Fatal("optional denial not cached")
	}
	if token, err := app.access(context.Background()); err != nil || token != "runtime-only" || calls != 2 {
		t.Fatalf("optional denial affected runtime: %q %v", token, err)
	}
}

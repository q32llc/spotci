package platform

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/q32llc/spotci/internal/contract"
)

type Registration struct {
	ID   int64
	Name string
	JIT  string
}

// RunnerReference is the durable registration identity. GroupID scopes the
// name lookup only when GitHub's registration response did not yield an ID.
type RunnerReference struct {
	ID      int64
	Name    string
	GroupID int64
}
type GitHub interface {
	Register(context.Context, string) (Registration, error)
	FindRunner(context.Context, RunnerReference) (int64, error)
	Remove(context.Context, RunnerReference) error
	Job(context.Context, int64) (contract.Job, error)
}
type GitHubApp struct {
	http               *http.Client
	key                *rsa.PrivateKey
	cfg                Config
	mu                 sync.Mutex
	token              string
	expires            time.Time
	writeToken         string
	writeExpires       time.Time
	contentsMu         sync.Mutex
	contentsToken      string
	contentsExpires    time.Time
	contentsRetryAfter time.Time
}

func NewGitHubApp(cfg Config) (*GitHubApp, error) {
	data, err := os.ReadFile(cfg.PrivateKeyFile)
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, errors.New("invalid GitHub App PEM")
	}
	key, err := x509.ParsePKCS1PrivateKey(block.Bytes)
	if err != nil {
		parsed, parseErr := x509.ParsePKCS8PrivateKey(block.Bytes)
		if parseErr != nil {
			return nil, errors.New("invalid GitHub App private key")
		}
		var ok bool
		key, ok = parsed.(*rsa.PrivateKey)
		if !ok {
			return nil, errors.New("GitHub App key must be RSA")
		}
	}
	return &GitHubApp{http: &http.Client{Timeout: 25 * time.Second}, key: key, cfg: cfg}, nil
}
func (a *GitHubApp) jwt(now time.Time) (string, error) {
	encode := base64.RawURLEncoding.EncodeToString
	data, err := json.Marshal(map[string]any{"iat": now.Add(-30 * time.Second).Unix(), "exp": now.Add(8 * time.Minute).Unix(), "iss": a.cfg.AppID})
	if err != nil {
		return "", err
	}
	unsigned := encode([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + encode(data)
	hash := sha256.Sum256([]byte(unsigned))
	sig, err := rsa.SignPKCS1v15(rand.Reader, a.key, crypto.SHA256, hash[:])
	return unsigned + "." + encode(sig), err
}
func (a *GitHubApp) access(ctx context.Context) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.expires.After(time.Now().Add(time.Minute)) {
		return a.token, nil
	}
	jwt, err := a.jwt(time.Now())
	if err != nil {
		return "", err
	}
	var out struct {
		Token   string    `json:"token"`
		Expires time.Time `json:"expires_at"`
	}
	endpoint := "https://api.github.com/app/installations/" + strconv.FormatInt(a.cfg.InstallationID, 10) + "/access_tokens"
	err = request(ctx, a.http, http.MethodPost, endpoint, jwt, map[string]any{"permissions": map[string]string{"organization_self_hosted_runners": "write", "actions": "read"}}, &out)
	if err != nil {
		return "", err
	}
	if out.Token == "" {
		return "", errors.New("installation response missing token")
	}
	a.token, a.expires = out.Token, out.Expires
	return out.Token, nil
}
func (a *GitHubApp) runners() string {
	return "https://api.github.com/orgs/" + url.PathEscape(a.cfg.Org) + "/actions/runners"
}
func (a *GitHubApp) Register(ctx context.Context, name string) (Registration, error) {
	return a.RegisterInLocation(ctx, name, "")
}
func (a *GitHubApp) RegisterInLocation(ctx context.Context, name, location string) (Registration, error) {
	return a.registerLabels(ctx, name, a.cfg.RunnerGroupID, a.vmLabels(location))
}
func (a *GitHubApp) vmLabels(location string) []string {
	labels := []string{"self-hosted", "Linux", "X64", "spotci"}
	if location != "" {
		labels = append(labels, regionLabelPrefix+location)
		if location == a.cfg.Region {
			labels = append(labels, regionLabelPrefix+"primary")
		}
		if location == a.cfg.SecondaryRegion {
			labels = append(labels, regionLabelPrefix+"secondary")
		}
	}
	return labels
}
func (a *GitHubApp) registerLabels(ctx context.Context, name string, groupID int64, labels []string) (Registration, error) {
	token, err := a.access(ctx)
	if err != nil {
		return Registration{}, err
	}
	var out struct {
		Runner struct {
			ID   int64  `json:"id"`
			Name string `json:"name"`
		} `json:"runner"`
		JIT string `json:"encoded_jit_config"`
	}
	err = request(ctx, a.http, http.MethodPost, a.runners()+"/generate-jitconfig", token, map[string]any{"name": name, "runner_group_id": groupID, "labels": labels, "work_folder": "_work"}, &out)
	if err != nil {
		return Registration{}, err
	}
	if out.Runner.ID <= 0 || out.Runner.Name != name || out.JIT == "" {
		return Registration{}, errors.New("invalid JIT registration response")
	}
	return Registration{ID: out.Runner.ID, Name: name, JIT: out.JIT}, nil
}
func (a *GitHubApp) Remove(ctx context.Context, runner RunnerReference) error {
	if runner.ID < 0 {
		return errors.New("invalid GitHub runner ID")
	}
	if runner.ID == 0 && runner.Name == "" {
		return nil
	}
	token, err := a.access(ctx)
	if err != nil {
		return err
	}
	id := runner.ID
	if id == 0 {
		id, err = a.findAmbiguousRunner(ctx, token, runner)
		if err != nil || id == 0 {
			return err
		}
	}
	err = request(ctx, a.http, http.MethodDelete, a.runners()+"/"+strconv.FormatInt(id, 10), token, nil, nil)
	var remote *httpError
	if errors.As(err, &remote) && remote.Status == http.StatusNotFound {
		return nil
	}
	return err
}

func (a *GitHubApp) FindRunner(ctx context.Context, runner RunnerReference) (int64, error) {
	if runner.ID < 0 {
		return 0, errors.New("invalid GitHub runner ID")
	}
	if runner.ID != 0 || runner.Name == "" {
		return runner.ID, nil
	}
	token, err := a.access(ctx)
	if err != nil {
		return 0, err
	}
	return a.findAmbiguousRunner(ctx, token, runner)
}

// An uncertain POST has only a pre-journaled deterministic name. Read the
// entire intended runner group and require a unique exact match before
// deleting anything. An incomplete or changing listing cannot prove absence
// or uniqueness.
func (a *GitHubApp) findAmbiguousRunner(ctx context.Context, token string, runner RunnerReference) (int64, error) {
	runners, err := a.runnerGroupRunners(ctx, token, runner.GroupID, 0)
	if err != nil {
		return 0, err
	}
	match := int64(0)
	for _, item := range runners {
		if item.Name == runner.Name {
			if match != 0 {
				return 0, errors.New("multiple exact runner names in intended group; cleanup requires investigation")
			}
			match = item.ID
		}
	}
	return match, nil
}

func (a *GitHubApp) Job(ctx context.Context, id int64) (contract.Job, error) {
	token, err := a.access(ctx)
	if err != nil {
		return contract.Job{}, err
	}
	var j githubJob
	endpoint := fmt.Sprintf("https://api.github.com/repos/%s/actions/jobs/%d", a.cfg.Repository, id)
	if err = request(ctx, a.http, http.MethodGet, endpoint, token, nil, &j); err != nil {
		return contract.Job{}, err
	}
	return j.contract(a.cfg.InstallationID, a.cfg.Repository), nil
}

// Run operations are isolated from worker registration. Ordinary read and
// runner requests continue to use the original least-privilege token.
type runObservation struct {
	WorkflowID int64  `json:"workflow_id"`
	HeadSHA    string `json:"head_sha"`
	Path       string `json:"path"`
	ID         int64  `json:"id"`
	Attempt    int    `json:"run_attempt"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
}
type githubActions interface {
	Run(context.Context, int64) (runObservation, error)
	RunJobs(context.Context, int64, int) ([]contract.Job, error)
	CancelRun(context.Context, int64) error
	RerunJob(context.Context, int64) error
}

func (a *GitHubApp) actionsWrite(ctx context.Context) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.writeExpires.After(time.Now().Add(time.Minute)) {
		return a.writeToken, nil
	}
	jwt, err := a.jwt(time.Now())
	if err != nil {
		return "", err
	}
	var out struct {
		Token   string    `json:"token"`
		Expires time.Time `json:"expires_at"`
	}
	endpoint := "https://api.github.com/app/installations/" + strconv.FormatInt(a.cfg.InstallationID, 10) + "/access_tokens"
	err = request(ctx, a.http, http.MethodPost, endpoint, jwt, map[string]any{
		"repositories": []string{a.cfg.Repository[strings.LastIndex(a.cfg.Repository, "/")+1:]},
		"permissions":  map[string]string{"actions": "write"},
	}, &out)
	if err != nil {
		return "", err
	}
	if out.Token == "" {
		return "", errors.New("installation response missing Actions write token")
	}
	a.writeToken, a.writeExpires = out.Token, out.Expires
	return out.Token, nil
}
func (a *GitHubApp) actionURL(path string) string {
	return "https://api.github.com/repos/" + a.cfg.Repository + "/actions/" + path
}
func (a *GitHubApp) Run(ctx context.Context, id int64) (runObservation, error) {
	token, err := a.access(ctx)
	if err != nil {
		return runObservation{}, err
	}
	var out runObservation
	err = request(ctx, a.http, http.MethodGet, a.actionURL(fmt.Sprintf("runs/%d", id)), token, nil, &out)
	return out, err
}
func (a *GitHubApp) RunJobs(ctx context.Context, id int64, attempt int) ([]contract.Job, error) {
	token, err := a.access(ctx)
	if err != nil {
		return nil, err
	}
	var jobs []contract.Job
	total := -1
	seen := map[int64]bool{}
	for page := 1; page <= 10; page++ {
		var out struct {
			Jobs  []githubJob `json:"jobs"`
			Total int         `json:"total_count"`
		}
		err = request(ctx, a.http, http.MethodGet, a.actionURL(fmt.Sprintf("runs/%d/attempts/%d/jobs?per_page=100&page=%d", id, attempt, page)), token, nil, &out)
		if err != nil {
			return nil, err
		}
		if total == -1 {
			total = out.Total
		}
		if total != out.Total || total < 0 || len(out.Jobs) > 100 || len(jobs)+len(out.Jobs) > total {
			return nil, errors.New("GitHub returned an inconsistent attempt job listing")
		}
		for _, j := range out.Jobs {
			if j.RunID != id || j.Attempt != attempt || j.ID <= 0 || seen[j.ID] {
				return nil, errors.New("GitHub returned an invalid or duplicate attempt job")
			}
			seen[j.ID] = true
			jobs = append(jobs, j.contract(a.cfg.InstallationID, a.cfg.Repository))
		}
		if len(jobs) == total {
			return jobs, nil
		}
		if len(out.Jobs) < 100 {
			return nil, errors.New("GitHub returned an incomplete attempt job listing")
		}
	}
	return nil, errors.New("run exceeds bounded sibling enumeration")
}
func (a *GitHubApp) CancelRun(ctx context.Context, id int64) error {
	token, err := a.actionsWrite(ctx)
	if err != nil {
		return err
	}
	return request(ctx, a.http, http.MethodPost, a.actionURL(fmt.Sprintf("runs/%d/cancel", id)), token, nil, nil)
}
func (a *GitHubApp) RerunJob(ctx context.Context, id int64) error {
	token, err := a.actionsWrite(ctx)
	if err != nil {
		return err
	}
	return request(ctx, a.http, http.MethodPost, a.actionURL(fmt.Sprintf("jobs/%d/rerun", id)), token, nil, nil)
}

// WorkflowBlob is optional. The token is restricted to Contents read for the
// selected repository; routine GitHub job/runner calls never require it.
type workflowIdentityReader interface {
	WorkflowBlob(context.Context, string, string) (string, error)
}

func gitObjectID(value string) bool {
	if len(value) != 40 && len(value) != 64 {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}
func workflowFile(value string) (string, bool) {
	if path, ref, found := strings.Cut(value, "@"); found {
		if !strings.HasPrefix(ref, "refs/") && !gitObjectID(ref) {
			return "", false
		}
		value = path
	}
	if !strings.HasPrefix(value, ".github/workflows/") {
		return "", false
	}
	name := strings.TrimPrefix(value, ".github/workflows/")
	if name == "" || strings.ContainsAny(name, "/\\?#") || strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".yml") && !strings.HasSuffix(name, ".yaml") {
		return "", false
	}
	return value, true
}
func (a *GitHubApp) contentsAccess(ctx context.Context) (string, error) {
	a.contentsMu.Lock()
	defer a.contentsMu.Unlock()
	now := time.Now()
	if a.contentsExpires.After(now.Add(time.Minute)) {
		return a.contentsToken, nil
	}
	if now.Before(a.contentsRetryAfter) {
		return "", errors.New("optional Contents capability temporarily unavailable")
	}
	jwt, err := a.jwt(now)
	if err != nil {
		return "", err
	}
	var out struct {
		Token   string    `json:"token"`
		Expires time.Time `json:"expires_at"`
	}
	endpoint := "https://api.github.com/app/installations/" + strconv.FormatInt(a.cfg.InstallationID, 10) + "/access_tokens"
	err = request(ctx, a.http, http.MethodPost, endpoint, jwt, map[string]any{
		"repositories": []string{a.cfg.Repository[strings.LastIndex(a.cfg.Repository, "/")+1:]},
		"permissions":  map[string]string{"contents": "read"},
	}, &out)
	if err != nil || out.Token == "" {
		a.contentsRetryAfter = now.Add(5 * time.Minute)
		return "", errors.New("optional Contents read token unavailable")
	}
	a.contentsToken, a.contentsExpires = out.Token, out.Expires
	return out.Token, nil
}
func (a *GitHubApp) WorkflowBlob(ctx context.Context, value, ref string) (string, error) {
	path, ok := workflowFile(value)
	if !ok || !gitObjectID(ref) {
		return "", errors.New("workflow file or immutable source ref unavailable")
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	token, err := a.contentsAccess(ctx)
	if err != nil {
		return "", err
	}
	segments := strings.Split(path, "/")
	for i, segment := range segments {
		segments[i] = url.PathEscape(segment)
	}
	endpoint := "https://api.github.com/repos/" + a.cfg.Repository + "/contents/" + strings.Join(segments, "/") + "?ref=" + url.QueryEscape(ref)
	var out struct {
		Path string `json:"path"`
		Type string `json:"type"`
		SHA  string `json:"sha"`
	}
	if err := request(ctx, a.http, http.MethodGet, endpoint, token, nil, &out); err != nil {
		var status *httpError
		if errors.As(err, &status) && (status.Status == 401 || status.Status == 403) {
			a.contentsMu.Lock()
			a.contentsToken = ""
			a.contentsExpires = time.Time{}
			a.contentsRetryAfter = time.Now().Add(5 * time.Minute)
			a.contentsMu.Unlock()
		}
		return "", err
	}
	if out.Path != path || out.Type != "file" || !gitObjectID(out.SHA) {
		return "", errors.New("unexpected workflow file metadata")
	}
	return strings.ToLower(out.SHA), nil
}

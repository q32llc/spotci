package platform

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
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
type GitHub interface {
	Register(context.Context, string) (Registration, error)
	Remove(context.Context, string) error
	Job(context.Context, int64) (contract.Job, error)
}
type GitHubApp struct {
	http         *http.Client
	key          *rsa.PrivateKey
	cfg          Config
	mu           sync.Mutex
	token        string
	expires      time.Time
	writeToken   string
	writeExpires time.Time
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
	err = request(ctx, a.http, http.MethodPost, a.runners()+"/generate-jitconfig", token, map[string]any{"name": name, "runner_group_id": a.cfg.RunnerGroupID, "labels": labels, "work_folder": "_work"}, &out)
	if err != nil {
		return Registration{}, err
	}
	if out.Runner.ID == 0 || out.Runner.Name != name || out.JIT == "" {
		return Registration{}, errors.New("invalid JIT registration response")
	}
	return Registration{ID: out.Runner.ID, Name: name, JIT: out.JIT}, nil
}
func (a *GitHubApp) Remove(ctx context.Context, name string) error {
	if name == "" {
		return nil
	}
	token, err := a.access(ctx)
	if err != nil {
		return err
	}
	var out struct {
		Runners []struct {
			ID   int64  `json:"id"`
			Name string `json:"name"`
		} `json:"runners"`
	}
	err = request(ctx, a.http, http.MethodGet, a.runners()+"?name="+url.QueryEscape(name), token, nil, &out)
	if err != nil {
		return err
	}
	for _, runner := range out.Runners {
		if runner.Name != name {
			continue
		}
		err = request(ctx, a.http, http.MethodDelete, a.runners()+"/"+strconv.FormatInt(runner.ID, 10), token, nil, nil)
		var remote *httpError
		if err != nil && !(errors.As(err, &remote) && remote.Status == 404) {
			return err
		}
	}
	return nil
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
	for page := 1; page <= 10; page++ {
		var out struct {
			Jobs  []githubJob `json:"jobs"`
			Total int         `json:"total_count"`
		}
		err = request(ctx, a.http, http.MethodGet, a.actionURL(fmt.Sprintf("runs/%d/attempts/%d/jobs?per_page=100&page=%d", id, attempt, page)), token, nil, &out)
		if err != nil {
			return nil, err
		}
		for _, j := range out.Jobs {
			if j.RunID != id {
				return nil, errors.New("GitHub returned a job from another run")
			}
			jobs = append(jobs, j.contract(a.cfg.InstallationID, a.cfg.Repository))
		}
		if len(jobs) >= out.Total || len(out.Jobs) < 100 {
			return jobs, nil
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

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
	http    *http.Client
	key     *rsa.PrivateKey
	cfg     Config
	mu      sync.Mutex
	token   string
	expires time.Time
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
	return a.registerLabels(ctx, name, a.cfg.RunnerGroupID, []string{"self-hosted", "Linux", "X64", "spotci"})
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

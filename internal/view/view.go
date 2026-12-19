// Package view presents the job API as an HTML timeline.
package view

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/q32llc/spotci/internal/contract"
	"github.com/q32llc/spotci/internal/jobclient"
)

//go:embed assets/* job.html
var files embed.FS

type Loader func(context.Context, int64) (contract.Job, error)
type Authorizer func(*http.Request) (string, error)

type page struct {
	Account                                    string
	Project                                    string
	Job                                        *contract.Job
	Error                                      string
	Summary                                    map[string]any
	Explanation                                map[string]any
	Connect                                    bool
	Origin                                     string
	MCPURL                                     string
	LocalCommand                               string
	History                                    map[string]any
	Filters                                    url.Values
	NextPage                                   string
	Role                                       string
	Operate                                    bool
	OperationKind, OperationTarget, Generation string
	Operation, Audit, Pool, Runner             map[string]any
	PoolList, RunnerList                       map[string]any
	Sizing                                     map[string]any
	ConfiguredSizes                            []any
	SelectedSize                               string
}

type Reader func(context.Context, string, url.Values) (map[string]any, error)

func New(load Loader, auth Authorizer, project string) http.Handler {
	return NewOperations(load, nil, auth, project, "")
}

func NewOperations(load Loader, read Reader, auth Authorizer, project, origin string, mcpURLs ...string) http.Handler {
	remoteURL := ""
	if len(mcpURLs) > 0 {
		remoteURL = mcpURLs[0]
	}
	return newOperatorOperations(load, read, auth, project, origin, remoteURL, OperatorAccess{})
}

func NewOperatorOperations(load Loader, read Reader, auth Authorizer, project, origin, remoteURL string, access OperatorAccess) http.Handler {
	return newOperatorOperations(load, read, auth, project, origin, remoteURL, access)
}

func newOperatorOperations(load Loader, read Reader, auth Authorizer, project, origin, remoteURL string, access OperatorAccess) http.Handler {
	tmpl := template.Must(template.New("job.html").Funcs(template.FuncMap{
		"operationKinds": func() []string {
			return contract.OperationKinds
		},
		"sizingNumber": sizingNumber,
		"sizingCost":   sizingCost,
		"sizingRate":   sizingRate,
		"sizingCPU":    sizingCPU,
		"status":       status,
		"state":        state,
		"label":        label,
		"elapsed":      elapsed,
		"stale": func(raw any) bool {
			t, err := time.Parse(time.RFC3339Nano, fmt.Sprint(raw))
			return err != nil || time.Since(t) > 30*time.Second
		},
		"stamp": func(t time.Time) string {
			if t.IsZero() {
				return "Unknown time"
			}
			return t.UTC().Format("15:04:05 UTC · Jan 2")
		},
	}).ParseFS(files, "job.html"))
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("GET /assets/", func(w http.ResponseWriter, r *http.Request) {
		http.FileServerFS(files).ServeHTTP(w, r)
	})
	render := func(w http.ResponseWriter, p page, code int) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(code)
		tmpl.Execute(w, p)
	}
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		account, err := auth(r)
		if err != nil {
			http.Error(w, "Sign in required", http.StatusUnauthorized)
			return
		}
		p := page{Account: account, Project: project, Origin: origin, Role: access.role(account)}
		if read != nil {
			p.Summary, err = read(r.Context(), "/v1/fleet", nil)
			if err != nil {
				p.Error = "Fleet observations are temporarily unavailable. Try again."
				render(w, p, http.StatusBadGateway)
				return
			}
		}
		render(w, p, http.StatusOK)
	})
	jobID := func(r *http.Request) (int64, error) { return strconv.ParseInt(r.PathValue("id"), 10, 64) }
	loadJob := func(r *http.Request) (contract.Job, string, int, string) {
		account, err := auth(r)
		if err != nil {
			return contract.Job{}, "", http.StatusUnauthorized, "Sign in required"
		}
		id, err := jobID(r)
		if err != nil || id <= 0 {
			return contract.Job{}, account, http.StatusBadRequest, "Enter a valid GitHub job ID."
		}
		job, err := load(r.Context(), id)
		if err != nil {
			var apiErr *jobclient.HTTPError
			if errors.As(err, &apiErr) && (apiErr.Status == 401 || apiErr.Status == 403) {
				return contract.Job{}, account, apiErr.Status, "Access denied."
			}
			if errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound {
				return contract.Job{}, account, http.StatusNotFound, "This job has not been observed in this installation."
			}
			return contract.Job{}, account, http.StatusBadGateway, "Job evidence is temporarily unavailable. Try again."
		}
		return job, account, http.StatusOK, ""
	}
	mux.HandleFunc("GET /lookup", func(w http.ResponseWriter, r *http.Request) {
		if _, err := auth(r); err != nil {
			http.Error(w, "Sign in required", http.StatusUnauthorized)
			return
		}
		id, err := strconv.ParseInt(r.URL.Query().Get("id"), 10, 64)
		if err != nil || id < 1 {
			render(w, page{Project: project, Error: "Enter a valid GitHub job ID."}, http.StatusBadRequest)
			return
		}
		http.Redirect(w, r, "/jobs/"+url.PathEscape(strconv.FormatInt(id, 10)), http.StatusSeeOther)
	})
	mux.HandleFunc("GET /jobs/{id}", func(w http.ResponseWriter, r *http.Request) {
		job, account, code, message := loadJob(r)
		p := page{Account: account, Project: project, Error: message, Role: access.role(account)}
		if code == http.StatusOK {
			p.Job = &job
			p.Sizing = sizingMap(job.Sizing)
			if read != nil {
				p.Explanation, _ = read(r.Context(), "/v1/jobs/"+strconv.FormatInt(job.ID, 10)+"/explain", nil)
				if summary, ok := p.Explanation["job"].(map[string]any); ok {
					p.Sizing, _ = summary["sizing"].(map[string]any)
				}
				if p.Sizing == nil {
					p.Sizing = sizingMap(job.Sizing)
				}
			}
		}
		render(w, p, code)
	})
	mux.HandleFunc("GET /v1/jobs/{id}", func(w http.ResponseWriter, r *http.Request) {
		job, _, code, message := loadJob(r)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		if code != http.StatusOK {
			json.NewEncoder(w).Encode(map[string]string{"error": message})
			return
		}
		json.NewEncoder(w).Encode(job)
	})
	if read != nil {
		identity := func(r *http.Request, account string) (map[string]any, error) {
			fleet, err := read(r.Context(), "/v1/fleet", nil)
			if err != nil {
				return nil, err
			}
			result := map[string]any{"account": account, "project": project, "installation_id": fleet["installation_id"], "role": access.role(account), "scopes": access.scopes(account), "server_version": "0.6.0", "observed_at": fleet["observed_at"], "health": fleet["health"]}
			if r.URL.Path == "/v1/doctor" {
				if parity, ok := fleet["runner_parity"]; ok {
					result["runner_parity"] = parity
				}
			}
			return result, nil
		}
		mux.HandleFunc("GET /connect", func(w http.ResponseWriter, r *http.Request) {
			account, err := auth(r)
			if err != nil {
				http.Error(w, "Sign in required", 401)
				return
			}
			target := origin
			if target == "" {
				target = "https://" + r.Host
			}
			render(w, page{Account: account, Project: project, Connect: true, Origin: target, MCPURL: remoteURL, LocalCommand: access.LocalCommand}, 200)
		})
		mux.HandleFunc("GET /history", func(w http.ResponseWriter, r *http.Request) {
			account, err := auth(r)
			if err != nil {
				http.Error(w, "Sign in required", 401)
				return
			}
			history, err := read(r.Context(), "/v1/jobs", r.URL.Query())
			p := page{Account: account, Project: project, History: history, Filters: r.URL.Query()}
			if cursor, ok := history["next_cursor"].(string); ok && cursor != "" {
				next := r.URL.Query()
				next.Set("cursor", cursor)
				p.NextPage = "/history?" + next.Encode()
			}
			if err != nil {
				p.Error = "Job history is temporarily unavailable."
				render(w, p, 502)
				return
			}
			render(w, p, 200)
		})
		for _, pattern := range []string{"/v1/fleet", "/v1/jobs", "/v1/jobs/{id}/explain", "/v1/jobs/{id}/sizing", "/v1/runners", "/v1/runners/{id}", "/v1/pools", "/v1/pools/{id}", "/v1/whoami", "/v1/doctor"} {
			mux.HandleFunc("GET "+pattern, func(w http.ResponseWriter, r *http.Request) {
				account, err := auth(r)
				if err != nil {
					http.Error(w, "Sign in required", 401)
					return
				}
				var data map[string]any
				if r.URL.Path == "/v1/whoami" || r.URL.Path == "/v1/doctor" {
					data, err = identity(r, account)
				} else {
					data, err = read(r.Context(), r.URL.Path, r.URL.Query())
				}
				w.Header().Set("Content-Type", "application/json")
				if err != nil {
					var httpErr *jobclient.HTTPError
					code := 502
					if errors.As(err, &httpErr) {
						code = httpErr.Status
					}
					w.WriteHeader(code)
					json.NewEncoder(w).Encode(map[string]string{"error": "Operations API unavailable"})
					return
				}
				json.NewEncoder(w).Encode(data)
			})
		}
	}
	registerOperations(mux, auth, access, project, origin, render)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; img-src 'self'; style-src 'self'; script-src 'self'; connect-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'")
		if expected := r.Header.Get("X-SpotCI-Expected-Account"); expected != "" && strings.HasPrefix(r.URL.Path, "/v1/") {
			account, err := auth(r)
			if err != nil {
				http.Error(w, "Sign in required", 401)
				return
			}
			if !strings.EqualFold(account, expected) {
				http.Error(w, fmt.Sprintf("Authenticated account %s differs from selected account %s", account, expected), 409)
				return
			}
		}
		mux.ServeHTTP(w, r)
	})
}

func status(job contract.Job) string {
	if job.Status == "completed" {
		if job.Conclusion == "" {
			return "Finished"
		}
		return label(job.Conclusion)
	}
	return label(job.Status)
}

func state(job contract.Job) string {
	if job.Status == "completed" {
		if job.Conclusion == "success" {
			return "success"
		}
		if job.Conclusion == "" {
			return "neutral"
		}
		return "failure"
	}
	return "active"
}

func label(s string) string {
	switch s {
	case "in_progress":
		return "Running"
	case "queued":
		return "Queued"
	case "boot":
		return "Worker booted"
	case "capacity_requested":
		return "Capacity requested"
	case "registered":
		return "Runner registered"
	case "retired":
		return "Worker retired"
	case "completed":
		return "Finished"
	case "success":
		return "Succeeded"
	}
	s = strings.ReplaceAll(s, "_", " ")
	if s == "" {
		return "Unknown"
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

func elapsed(events []contract.Event, at time.Time) string {
	var first time.Time
	for _, e := range events {
		if e.At.IsZero() {
			continue
		}
		if first.IsZero() || e.At.Before(first) {
			first = e.At
		}
	}
	if first.IsZero() || at.IsZero() || at.Before(first) {
		return "—"
	}
	d := at.Sub(first).Round(time.Second)
	return "+" + d.String()
}

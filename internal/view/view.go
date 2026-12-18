// Package view presents the job API as an HTML timeline.
package view

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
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
	Account string
	Project string
	Job     *contract.Job
	Error   string
}

func New(load Loader, auth Authorizer, project string) http.Handler {
	tmpl := template.Must(template.New("job.html").Funcs(template.FuncMap{
		"status":  status,
		"state":   state,
		"label":   label,
		"elapsed": elapsed,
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
			http.Error(w, "Google identity required", http.StatusUnauthorized)
			return
		}
		render(w, page{Account: account, Project: project}, http.StatusOK)
	})
	jobID := func(r *http.Request) (int64, error) { return strconv.ParseInt(r.PathValue("id"), 10, 64) }
	loadJob := func(r *http.Request) (contract.Job, string, int, string) {
		account, err := auth(r)
		if err != nil {
			return contract.Job{}, "", http.StatusUnauthorized, "Google identity required"
		}
		id, err := jobID(r)
		if err != nil || id <= 0 {
			return contract.Job{}, account, http.StatusBadRequest, "Enter a valid GitHub job ID."
		}
		job, err := load(r.Context(), id)
		if err != nil {
			var apiErr *jobclient.HTTPError
			if errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound {
				return contract.Job{}, account, http.StatusNotFound, "This job has not been observed in this installation."
			}
			return contract.Job{}, account, http.StatusBadGateway, "Job evidence is temporarily unavailable. Try again."
		}
		return job, account, http.StatusOK, ""
	}
	mux.HandleFunc("GET /lookup", func(w http.ResponseWriter, r *http.Request) {
		if _, err := auth(r); err != nil {
			http.Error(w, "Google identity required", http.StatusUnauthorized)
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
		p := page{Account: account, Project: project, Error: message}
		if code == http.StatusOK {
			p.Job = &job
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
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; img-src 'self'; style-src 'self'; script-src 'self'; connect-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'")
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

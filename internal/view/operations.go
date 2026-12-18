package view

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/q32llc/spotci/internal/contract"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/q32llc/spotci/internal/jobclient"
)

// OperatorAccess binds server-verified account and scope to controller calls.
type OperatorAccess struct {
	Role  func(account string) string
	Read  func(context.Context, string, string, url.Values) (map[string]any, error)
	Write func(context.Context, string, string, any) (map[string]any, error)
}

func (a OperatorAccess) role(account string) string {
	if a.Role != nil && a.Role(account) == "operator" {
		return "operator"
	}
	return "viewer"
}

func (a OperatorAccess) scopes(account string) []string {
	if a.role(account) == "operator" {
		return []string{"spotci.read", "spotci.write"}
	}
	return []string{"spotci.read"}
}

func operationError(w http.ResponseWriter, err error) {
	var apiErr *jobclient.HTTPError
	code, message := http.StatusBadGateway, "Operations API unavailable"
	if errors.As(err, &apiErr) {
		code, message = apiErr.Status, apiErr.Error()
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": message})
}

func registerOperations(mux *http.ServeMux, auth Authorizer, access OperatorAccess, project, origin string, render func(http.ResponseWriter, page, int)) {
	if access.Read == nil || access.Write == nil {
		return
	}
	for _, route := range []string{"/v1/operations/{id}", contract.AuditPath} {
		mux.HandleFunc("GET "+route, func(w http.ResponseWriter, r *http.Request) {
			account, err := auth(r)
			if err != nil {
				http.Error(w, "Google identity required", 401)
				return
			}
			result, err := access.Read(r.Context(), account, r.URL.Path, r.URL.Query())
			if err != nil {
				operationError(w, err)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(result)
		})
	}
	for _, route := range []string{contract.OperationPreviewPath, contract.OperationCommitPath} {
		mux.HandleFunc("POST "+route, func(w http.ResponseWriter, r *http.Request) {
			account, err := auth(r)
			if err != nil {
				http.Error(w, "Google identity required", 401)
				return
			}
			if access.role(account) != "operator" {
				operationError(w, &jobclient.HTTPError{Status: 403, Message: "Operator role and write scope required"})
				return
			}
			// Browser requests must be same-origin; CLI sends an authenticated JSON request without Origin.
			expected := strings.TrimRight(origin, "/")
			if expected == "" {
				expected = "https://" + r.Host
			}
			if source := r.Header.Get("Origin"); source != "" && source != expected {
				operationError(w, &jobclient.HTTPError{Status: 403, Message: "Cross-origin operation rejected"})
				return
			}
			if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" && site != "none" {
				operationError(w, &jobclient.HTTPError{Status: 403, Message: "Cross-origin operation rejected"})
				return
			}
			if strings.Split(r.Header.Get("Content-Type"), ";")[0] != "application/json" {
				operationError(w, &jobclient.HTTPError{Status: 415, Message: "JSON request required"})
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
			decoder := json.NewDecoder(r.Body)
			decoder.UseNumber()
			var body map[string]any
			if decoder.Decode(&body) != nil || body == nil || decoder.Decode(new(any)) != io.EOF {
				operationError(w, &jobclient.HTTPError{Status: 400, Message: "Invalid JSON operation"})
				return
			}
			result, err := access.Write(r.Context(), account, r.URL.Path, body)
			if err != nil {
				operationError(w, err)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(result)
		})
	}
	mux.HandleFunc("GET /operate", func(w http.ResponseWriter, r *http.Request) {
		account, err := auth(r)
		if err != nil {
			http.Error(w, "Google identity required", 401)
			return
		}
		p := page{Account: account, Project: project, Operate: true, Role: access.role(account), OperationKind: r.URL.Query().Get("kind"), OperationTarget: r.URL.Query().Get("target"), Generation: r.URL.Query().Get("generation")}
		p.SelectedSize = r.URL.Query().Get("size")
		if p.Role == "operator" {
			if fleet, err := access.Read(r.Context(), account, "/v1/pools", nil); err == nil {
				if pools, ok := fleet["pools"].([]any); ok && len(pools) > 0 {
					if pool, ok := pools[0].(map[string]any); ok {
						p.ConfiguredSizes, _ = pool["configured_sizes"].([]any)
					}
				}
			}
		}
		render(w, p, 200)
	})
	mux.HandleFunc("GET /operations/{id}", func(w http.ResponseWriter, r *http.Request) {
		account, err := auth(r)
		if err != nil {
			http.Error(w, "Google identity required", 401)
			return
		}
		value, err := access.Read(r.Context(), account, contract.OperationsPath+url.PathEscape(r.PathValue("id")), nil)
		p := page{Account: account, Project: project, Role: access.role(account), Operation: value}
		if err != nil {
			p.Error = "Operation unavailable."
			render(w, p, 502)
			return
		}
		render(w, p, 200)
	})
	mux.HandleFunc("GET /audit", func(w http.ResponseWriter, r *http.Request) {
		account, err := auth(r)
		if err != nil {
			http.Error(w, "Google identity required", 401)
			return
		}
		result, err := access.Read(r.Context(), account, contract.AuditPath, r.URL.Query())
		p := page{Account: account, Project: project, Role: access.role(account), Audit: result}
		if err != nil {
			p.Error = "Audit history unavailable."
			render(w, p, 502)
			return
		}
		if cursor, ok := result["next_cursor"].(string); ok && cursor != "" {
			query := r.URL.Query()
			query.Set("cursor", cursor)
			p.NextPage = "/audit?" + query.Encode()
		}
		render(w, p, 200)
	})
	for _, kind := range []string{"pools", "runners"} {
		mux.HandleFunc("GET /"+kind, func(w http.ResponseWriter, r *http.Request) {
			account, err := auth(r)
			if err != nil {
				http.Error(w, "Google identity required", 401)
				return
			}
			result, err := access.Read(r.Context(), account, "/v1/"+kind, r.URL.Query())
			p := page{Account: account, Project: project, Role: access.role(account)}
			if err != nil {
				p.Error = "Observations unavailable."
				render(w, p, 502)
				return
			}
			if kind == "pools" {
				p.PoolList = result
			} else {
				p.RunnerList = result
			}
			if cursor, ok := result["next_cursor"].(string); ok && cursor != "" {
				p.NextPage = "/" + kind + "?cursor=" + url.QueryEscape(cursor)
			}
			render(w, p, 200)
		})

		mux.HandleFunc("GET /"+kind+"/{id}", func(w http.ResponseWriter, r *http.Request) {
			account, err := auth(r)
			if err != nil {
				http.Error(w, "Google identity required", 401)
				return
			}
			result, err := access.Read(r.Context(), account, "/v1/"+kind+"/"+url.PathEscape(r.PathValue("id")), nil)
			p := page{Account: account, Project: project, Role: access.role(account)}
			if err != nil {
				p.Error = "Observation unavailable."
				render(w, p, 502)
				return
			}
			if kind == "pools" {
				p.Pool = result
			} else {
				p.Runner = result
			}
			render(w, p, 200)
		})
	}
}

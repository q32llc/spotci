package view

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/q32llc/spotci/internal/contract"
)

func TestOperationConsoleAuthorizesPrincipalAndOrigin(t *testing.T) {
	var actor string
	calls := 0
	access := OperatorAccess{
		Role: func(account string) string {
			if account == "operator@example.com" {
				return "operator"
			}
			return "viewer"
		},
		Read: func(_ context.Context, account, path string, _ url.Values) (map[string]any, error) {
			actor = account
			return map[string]any{"id": "intent", "status": "previewed"}, nil
		},
		Write: func(_ context.Context, account, path string, body any) (map[string]any, error) {
			actor = account
			calls++
			return map[string]any{"id": "intent", "status": "previewed"}, nil
		},
	}
	handler := NewOperatorOperations(nil, nil, func(r *http.Request) (string, error) { return r.Header.Get("Test-Account"), nil }, "example", "https://spotci.example", "", access)
	request := func(method, path, account, origin, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Test-Account", account)
		r.Header.Set("Origin", origin)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set(contract.ActorHeader, "forged@example.com")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	body := `{"kind":"scale_pool","target":"default","limit":2,"duration_seconds":60}`
	if w := request("POST", contract.OperationPreviewPath, "viewer@example.com", "https://spotci.example", body); w.Code != 403 || calls != 0 {
		t.Fatalf("viewer write: %d", w.Code)
	}
	if w := request("POST", contract.OperationPreviewPath, "operator@example.com", "https://other.example", body); w.Code != 403 || calls != 0 {
		t.Fatalf("cross origin: %d", w.Code)
	}
	w := request("POST", contract.OperationPreviewPath, "operator@example.com", "https://spotci.example", body)
	if w.Code != 200 || calls != 1 || actor != "operator@example.com" {
		t.Fatalf("actor binding failed: %d %s", w.Code, actor)
	}
	var result map[string]any
	if json.Unmarshal(w.Body.Bytes(), &result) != nil || result["id"] != "intent" {
		t.Fatal("preview response missing")
	}
	w = request("GET", "/operate?kind=scale_pool&target=default", "operator@example.com", "", "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), "Review impact before confirming") {
		t.Fatal("operation review is missing")
	}
}

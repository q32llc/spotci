package contract

import "testing"

func TestEmailAllowed(t *testing.T) {
	for _, tc := range []struct {
		list, email string
		allowed     bool
	}{
		{"viewer@example.org, Operator@example.org", "operator@example.org", true},
		{"viewer@example.org, Operator@example.org", "other@example.org", false},
		{"admin@example.org", "min@example.org", false},
		{"", "", false},
		{"operator@example.org,", "", false},
	} {
		if got := EmailAllowed(tc.list, tc.email); got != tc.allowed {
			t.Fatalf("allowlist result for %q: %v", tc.email, got)
		}
	}
}

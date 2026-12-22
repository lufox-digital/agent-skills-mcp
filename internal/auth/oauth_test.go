package auth_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lufox-digital/agent-skills-mcp/internal/auth"
)

func TestVerifierMiddlewareAndCaching(t *testing.T) {
	var calls atomic.Int32
	oidc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		switch r.Header.Get("Authorization") {
		case "Bearer valid-token":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"sub":            "user-1",
				"email":          "alice@example.com",
				"email_verified": true,
			})
		case "Bearer wrong-domain":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"sub":            "user-2",
				"email":          "bob@other.org",
				"email_verified": true,
			})
		case "Bearer unverified":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"sub":            "user-3",
				"email":          "carol@example.com",
				"email_verified": false,
			})
		default:
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	defer oidc.Close()

	v := auth.NewVerifier("oidc", oidc.URL, []string{"example.com"}, time.Minute, 5*time.Second)
	protected := v.Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	cases := []struct {
		name       string
		authHeader string
		wantCode   int
	}{
		{"missing header", "", http.StatusUnauthorized},
		{"wrong domain", "Bearer wrong-domain", http.StatusUnauthorized},
		{"unverified email", "Bearer unverified", http.StatusUnauthorized},
		{"valid token first call", "Bearer valid-token", http.StatusOK},
		{"valid token cached call", "Bearer valid-token", http.StatusOK},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/mcp", nil)
			if tc.authHeader != "" {
				req.Header.Set("Authorization", tc.authHeader)
			}
			rec := httptest.NewRecorder()
			protected.ServeHTTP(rec, req)
			if rec.Code != tc.wantCode {
				t.Fatalf("status = %d, want %d", rec.Code, tc.wantCode)
			}
		})
	}

	// wrong-domain + unverified + valid-token (1st only, 2nd was cached) = 3 upstream calls.
	if got := calls.Load(); got != 3 {
		t.Fatalf("expected 3 OIDC calls (cached 2nd valid call), got %d", got)
	}
}

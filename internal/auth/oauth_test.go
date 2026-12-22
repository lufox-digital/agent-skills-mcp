package auth_test

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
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

	v := newVerifier(oidc.URL, nil)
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

func newVerifier(userInfoURL string, log *bytes.Buffer) *auth.Verifier {
	logger := slog.New(slog.DiscardHandler)
	if log != nil {
		logger = slog.New(slog.NewTextHandler(log, nil))
	}

	return auth.NewVerifier(auth.Options{
		Mode:           "oidc",
		UserInfoURL:    userInfoURL,
		AllowedDomains: []string{"example.com"},
		TTL:            time.Minute,
		HTTPTimeout:    5 * time.Second,
		Metadata: auth.NewResourceMetadata(
			&url.URL{Scheme: "https", Host: "skills.example.com", Path: "/mcp"}, "https://login.example.com"),
		Logger: logger,
	})
}

func TestMiddlewareFailureResponses(t *testing.T) {
	const pointer = `resource_metadata="https://skills.example.com/.well-known/oauth-protected-resource/mcp", scope="openid email"`

	cases := []struct {
		name          string
		upstream      int // 0 closes the connection, -1 closes it within the body
		token         string
		wantCode      int
		wantChallenge string
	}{
		{"no token", http.StatusOK, "", http.StatusUnauthorized, `Bearer realm="agent-skills-mcp", ` + pointer},
		{"rejected token", http.StatusUnauthorized, "secret-tok", http.StatusUnauthorized, `Bearer error="invalid_token", ` + pointer},
		{"provider error", http.StatusBadGateway, "secret-tok", http.StatusServiceUnavailable, ""},
		{"provider rate limit", http.StatusTooManyRequests, "secret-tok", http.StatusServiceUnavailable, ""},
		{"provider unreachable", 0, "secret-tok", http.StatusServiceUnavailable, ""},
		{"provider stops within the body", -1, "secret-tok", http.StatusServiceUnavailable, ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			oidc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.upstream == -1 {
					w.Header().Set("Content-Length", "100")
					_, _ = w.Write([]byte("{"))
					_ = http.NewResponseController(w).Flush()
				}
				if tc.upstream <= 0 {
					panic(http.ErrAbortHandler)
				}
				w.WriteHeader(tc.upstream)
			}))
			defer oidc.Close()

			var log bytes.Buffer
			req := httptest.NewRequest(http.MethodPost, "/mcp", nil)
			if tc.token != "" {
				req.Header.Set("Authorization", "Bearer "+tc.token)
			}
			rec := httptest.NewRecorder()
			newVerifier(oidc.URL, &log).Middleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				t.Error("request reached the protected handler")
			})).ServeHTTP(rec, req)

			if rec.Code != tc.wantCode || rec.Header().Get("WWW-Authenticate") != tc.wantChallenge {
				t.Fatalf("got %d %q\nwant %d %q", rec.Code, rec.Header().Get("WWW-Authenticate"), tc.wantCode, tc.wantChallenge)
			}
			if logged := strings.Contains(log.String(), "authentication failed"); logged != (tc.token != "") {
				t.Errorf("failure logged = %v for token %q", logged, tc.token)
			}
			if strings.Contains(log.String(), "secret-tok") {
				t.Errorf("log contains the token: %s", log.String())
			}
		})
	}
}

func TestResourceMetadataDocument(t *testing.T) {
	cases := []struct{ resource, target, wantURL string }{
		{"https://skills.example.com/mcp", "/.well-known/oauth-protected-resource/mcp", "https://skills.example.com/.well-known/oauth-protected-resource/mcp"},
		{"https://skills.example.com/mcp", "/.well-known/oauth-protected-resource", "https://skills.example.com/.well-known/oauth-protected-resource/mcp"},
		{"https://skills.example.com/a/mcp/", "/.well-known/oauth-protected-resource/a/mcp", "https://skills.example.com/.well-known/oauth-protected-resource/a/mcp"},
		{"https://skills.example.com", "/.well-known/oauth-protected-resource", "https://skills.example.com/.well-known/oauth-protected-resource"},
	}

	for _, tc := range cases {
		t.Run(tc.resource+" "+tc.target, func(t *testing.T) {
			u, err := url.Parse(tc.resource)
			if err != nil {
				t.Fatal(err)
			}
			m := auth.NewResourceMetadata(u, "https://login.example.com")
			if m.URL() != tc.wantURL {
				t.Errorf("URL() = %q, want %q", m.URL(), tc.wantURL)
			}

			rec := httptest.NewRecorder()
			m.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.target, nil))

			var got struct {
				Resource             string   `json:"resource"`
				AuthorizationServers []string `json:"authorization_servers"`
				Scopes               []string `json:"scopes_supported"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatalf("decode %d %q: %v", rec.Code, rec.Body, err)
			}
			if got.Resource != tc.resource || strings.Join(got.AuthorizationServers, ",") != "https://login.example.com" ||
				strings.Join(got.Scopes, " ") != "openid email" {
				t.Fatalf("document = %+v", got)
			}
		})
	}

	m := auth.NewResourceMetadata(&url.URL{Scheme: "https", Host: "skills.example.com", Path: "/mcp"}, "https://login.example.com")
	for _, tc := range []struct {
		method, target string
		want           int
	}{
		{http.MethodGet, "/.well-known/oauth-protected-resource/other", http.StatusNotFound},
		{http.MethodPost, "/.well-known/oauth-protected-resource", http.StatusMethodNotAllowed},
	} {
		rec := httptest.NewRecorder()
		m.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.target, nil))
		if rec.Code != tc.want {
			t.Errorf("%s %s = %d, want %d", tc.method, tc.target, rec.Code, tc.want)
		}
	}
}

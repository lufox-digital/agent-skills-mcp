package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/lufox-digital/agent-skills-mcp/internal/config"
	"github.com/lufox-digital/agent-skills-mcp/internal/store"
	mpsync "github.com/lufox-digital/agent-skills-mcp/internal/sync"
)

// newTestMux wires the mux without marketplaces, so a triggered sync finishes
// without network access and only sets LastSyncAt.
func newTestMux(t *testing.T, cfg config.Config) (http.Handler, *store.Store) {
	t.Helper()

	logger := slog.New(slog.DiscardHandler)
	st := store.New()
	syncer := mpsync.New(cfg, st, logger)

	return buildMux(t.Context(), cfg, st, syncer, logger), st
}

func serve(h http.Handler, method, target, body string, header map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	for k, v := range header {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	return rec
}

func sign(secret, body string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(body))

	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func TestHealthz(t *testing.T) {
	h, st := newTestMux(t, config.Config{AuthMode: "oidc"})
	st.Replace(nil, store.SyncStats{TotalSkills: 3, BySource: map[string]int{"public": 3}, Errors: []string{"internal detail"}})

	rec := serve(h, http.MethodGet, "/healthz", "", nil)
	var got struct {
		Status      string         `json:"status"`
		TotalSkills int            `json:"total_skills"`
		BySource    map[string]int `json:"by_source"`
		SyncErrors  int            `json:"sync_errors"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if rec.Code != http.StatusOK || got.Status != "ok" || got.TotalSkills != 3 || got.BySource["public"] != 3 {
		t.Fatalf("GET /healthz = %d %+v", rec.Code, got)
	}

	if got.SyncErrors != 1 || strings.Contains(rec.Body.String(), "internal detail") {
		t.Fatalf("body = %s, want the number of sync errors without their text", rec.Body)
	}

	if rec := serve(h, http.MethodHead, "/healthz", "", nil); rec.Code != http.StatusOK || rec.Body.Len() != 0 {
		t.Fatalf("HEAD /healthz = %d with %d body bytes, want 200 without body", rec.Code, rec.Body.Len())
	}
	if rec := serve(h, http.MethodPost, "/healthz", "", nil); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /healthz = %d, want 405", rec.Code)
	}
}

func TestMCPEndpointAuthentication(t *testing.T) {
	const ping = `{"jsonrpc":"2.0","id":1,"method":"ping"}`

	protected, _ := newTestMux(t, config.Config{AuthMode: "oidc"})
	if rec := serve(protected, http.MethodPost, "/mcp", ping, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("oidc mode without token = %d, want 401", rec.Code)
	}

	open, _ := newTestMux(t, config.Config{AuthMode: "disabled"})
	if rec := serve(open, http.MethodPost, "/mcp", ping, nil); rec.Code != http.StatusOK {
		t.Fatalf("disabled mode = %d, want 200", rec.Code)
	}
}

func TestSignInDiscovery(t *testing.T) {
	publicURL := &url.URL{Scheme: "https", Host: "skills.example.com", Path: "/mcp"}
	const metadataPath = "/.well-known/oauth-protected-resource/mcp"

	h, _ := newTestMux(t, config.Config{AuthMode: "oidc", PublicURL: publicURL, OAuthIssuerURL: "https://login.example.com"})
	challenge := serve(h, http.MethodPost, "/mcp", "{}", nil).Header().Get("WWW-Authenticate")
	if !strings.Contains(challenge, `resource_metadata="https://skills.example.com`+metadataPath+`"`) {
		t.Fatalf("WWW-Authenticate = %q", challenge)
	}
	for _, target := range []string{metadataPath, "/.well-known/oauth-protected-resource"} {
		rec := serve(h, http.MethodGet, target, "", nil)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"authorization_servers":["https://login.example.com"]`) {
			t.Errorf("GET %s = %d %s", target, rec.Code, rec.Body)
		}
	}

	for name, cfg := range map[string]config.Config{
		"without public URL":     {AuthMode: "oidc"},
		"without authentication": {AuthMode: "disabled", PublicURL: publicURL},
	} {
		h, _ := newTestMux(t, cfg)
		if rec := serve(h, http.MethodGet, metadataPath, "", nil); rec.Code != http.StatusNotFound {
			t.Errorf("%s: GET %s = %d, want 404", name, metadataPath, rec.Code)
		}
	}
}

func TestMCPEndpointOrigin(t *testing.T) {
	h, _ := newTestMux(t, config.Config{AuthMode: "disabled", AllowedOrigins: []string{"https://app.example.com"}})

	for origin, want := range map[string]int{
		"":                         http.StatusOK,
		"https://app.example.com":  http.StatusOK,
		"https://App.Example.com":  http.StatusOK,
		"https://evil.example.net": http.StatusForbidden,
		"http://app.example.com":   http.StatusForbidden,
		"null":                     http.StatusForbidden,
	} {
		header := map[string]string{}
		if origin != "" {
			header["Origin"] = origin
		}
		if rec := serve(h, http.MethodPost, "/mcp", `{"jsonrpc":"2.0","id":1,"method":"ping"}`, header); rec.Code != want {
			t.Errorf("Origin %q = %d, want %d", origin, rec.Code, want)
		}
	}
}

func TestChatClientOriginsReachSignIn(t *testing.T) {
	t.Setenv("MARKETPLACES_JSON", "")
	t.Setenv("PUBLIC_MARKETPLACE_REPO", "org/repo")
	t.Setenv("AUTH_MODE", "oidc")
	t.Setenv("ALLOWED_EMAIL_DOMAINS", "example.com")
	t.Setenv("ALLOWED_ORIGINS", "https://app.example.com")

	for publicURL, wantChat := range map[string]int{
		"https://skills.example.com/mcp": http.StatusUnauthorized,
		"":                               http.StatusForbidden,
	} {
		t.Setenv("MCP_PUBLIC_URL", publicURL)

		cfg, err := config.Load()
		if err != nil {
			t.Fatalf("Load() unexpected error: %v", err)
		}
		h, _ := newTestMux(t, cfg)

		for origin, want := range map[string]int{
			"https://claude.ai":              wantChat,
			"https://claude.com":             wantChat,
			"https://chatgpt.com":            wantChat,
			"https://app.example.com":        http.StatusUnauthorized,
			"https://claude.ai.evil.example": http.StatusForbidden,
			"http://claude.ai":               http.StatusForbidden,
		} {
			rec := serve(h, http.MethodPost, "/mcp", "{}", map[string]string{"Origin": origin})
			if rec.Code != want {
				t.Errorf("MCP_PUBLIC_URL %q, Origin %q = %d, want %d", publicURL, origin, rec.Code, want)
			}
		}
	}
}

func TestWebhooksAreNotRegisteredWithoutSecret(t *testing.T) {
	h, _ := newTestMux(t, config.Config{AuthMode: "oidc"})

	for _, target := range []string{"/webhooks/github", "/webhooks/gitlab"} {
		if rec := serve(h, http.MethodPost, target, "{}", nil); rec.Code != http.StatusNotFound {
			t.Errorf("POST %s = %d, want 404", target, rec.Code)
		}
	}
}

func TestWebhooks(t *testing.T) {
	const (
		hubKey = "hub-test"
		labKey = "lab-test"
		body   = `{"ref":"refs/heads/main"}`
	)

	cases := []struct {
		name     string
		method   string
		target   string
		header   map[string]string
		wantCode int
	}{
		{"github wrong method", http.MethodGet, "/webhooks/github", nil, http.StatusMethodNotAllowed},
		{"github missing signature", http.MethodPost, "/webhooks/github", nil, http.StatusUnauthorized},
		{
			"github malformed signature", http.MethodPost, "/webhooks/github",
			map[string]string{"X-Hub-Signature-256": "sha256=zz"}, http.StatusUnauthorized,
		},
		{
			"github signature with wrong key", http.MethodPost, "/webhooks/github",
			map[string]string{"X-Hub-Signature-256": sign("other", body)}, http.StatusUnauthorized,
		},
		{
			"github signature of another body", http.MethodPost, "/webhooks/github",
			map[string]string{"X-Hub-Signature-256": sign(hubKey, "{}")}, http.StatusUnauthorized,
		},
		{
			"github valid signature", http.MethodPost, "/webhooks/github",
			map[string]string{"X-Hub-Signature-256": sign(hubKey, body)}, http.StatusAccepted,
		},
		{"gitlab wrong method", http.MethodGet, "/webhooks/gitlab", nil, http.StatusMethodNotAllowed},
		{"gitlab missing token", http.MethodPost, "/webhooks/gitlab", nil, http.StatusUnauthorized},
		{
			"gitlab wrong token of equal length", http.MethodPost, "/webhooks/gitlab",
			map[string]string{"X-Gitlab-Token": "lab-tesT"}, http.StatusUnauthorized,
		},
		{
			"gitlab valid token", http.MethodPost, "/webhooks/gitlab",
			map[string]string{"X-Gitlab-Token": labKey}, http.StatusAccepted,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h, st := newTestMux(t, config.Config{
					AuthMode:            "oidc",
					GitHubWebhookSecret: hubKey,
					GitLabWebhookToken:  labKey,
				})

				rec := serve(h, tc.method, tc.target, body, tc.header)
				if rec.Code != tc.wantCode {
					t.Fatalf("status = %d, want %d", rec.Code, tc.wantCode)
				}

				synctest.Wait()

				synced := !st.Stats().LastSyncAt.IsZero()
				if wantSync := tc.wantCode == http.StatusAccepted; synced != wantSync {
					t.Fatalf("sync triggered = %v, want %v", synced, wantSync)
				}
			})
		})
	}
}

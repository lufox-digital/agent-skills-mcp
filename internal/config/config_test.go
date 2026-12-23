package config_test

import (
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/lufox-digital/agent-skills-mcp/internal/config"
)

func TestLoadDualMarketplaces(t *testing.T) {
	t.Setenv("MARKETPLACES_JSON", "")
	t.Setenv("PUBLIC_MARKETPLACE_REPO", "lufox-digital/claude-code-marketplace")
	t.Setenv("INTERNAL_GITLAB_HOST", "https://git.example.com/")
	t.Setenv("INTERNAL_MARKETPLACE_REPO", "platform/skills-marketplace")
	t.Setenv("ALLOWED_EMAIL_DOMAINS", "example.com,corp.example.org")
	t.Setenv("AUTH_MODE", "oidc")

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
	if len(cfg.Marketplaces) != 2 {
		t.Fatalf("expected 2 marketplaces, got %d", len(cfg.Marketplaces))
	}
	if cfg.Marketplaces[1].Host != "git.example.com" {
		t.Fatalf("expected cleaned host git.example.com, got %q", cfg.Marketplaces[1].Host)
	}
	if _, ok := cfg.AllowedHosts["git.example.com"]; !ok {
		t.Fatal("expected internal gitlab host in AllowedHosts")
	}
	if len(cfg.AllowedEmailDomains) != 2 {
		t.Fatalf("expected 2 allowed domains, got %d", len(cfg.AllowedEmailDomains))
	}
}

func TestLoadMarketplacesJSON(t *testing.T) {
	t.Setenv("MARKETPLACES_JSON", `[{"id":"custom","platform":"github","repo":"org/repo","priority":50}]`)
	t.Setenv("AUTH_MODE", "disabled")

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
	if len(cfg.Marketplaces) != 1 || cfg.Marketplaces[0].ID != "custom" || cfg.Marketplaces[0].Host != "github.com" {
		t.Fatalf("unexpected marketplaces: %+v", cfg.Marketplaces)
	}
}

func TestLoadRejectsMissingConfig(t *testing.T) {
	t.Setenv("MARKETPLACES_JSON", "")
	t.Setenv("PUBLIC_MARKETPLACE_REPO", "")
	t.Setenv("INTERNAL_MARKETPLACE_REPO", "")
	t.Setenv("ALLOWED_EMAIL_DOMAINS", "example.com")

	if _, err := config.Load(); err == nil {
		t.Fatal("expected error when no marketplaces are configured")
	}
}

func TestLoadRejectsOIDCWithoutDomains(t *testing.T) {
	t.Setenv("PUBLIC_MARKETPLACE_REPO", "org/repo")
	t.Setenv("AUTH_MODE", "oidc")
	t.Setenv("ALLOWED_EMAIL_DOMAINS", "")

	if _, err := config.Load(); err == nil {
		t.Fatal("expected error when AUTH_MODE=oidc and ALLOWED_EMAIL_DOMAINS is empty")
	}
}

func TestLoadRejectsInvalidMarketplacesJSON(t *testing.T) {
	cases := []struct{ name, json, wantErr string }{
		{"syntax", "[", "invalid MARKETPLACES_JSON"},
		{"missing repo", `[{"id":"a","platform":"github"}]`, "requires id, host, and repo"},
		{"unknown platform", `[{"id":"a","platform":"svn","host":"h","repo":"r"}]`, "unsupported platform"},
		{"github on another host", `[{"id":"a","platform":"github","host":"ghe.example.com","repo":"o/r"}]`, "supports only host github.com"},
		{"repeated id", `[{"id":"a","platform":"github","repo":"o/r"},{"id":"A","platform":"github","repo":"o/s"}]`, `repeats id "a"`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("MARKETPLACES_JSON", tc.json)
			t.Setenv("AUTH_MODE", "disabled")

			if _, err := config.Load(); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %v, want one containing %q", err, tc.wantErr)
			}
		})
	}
}

func TestLoadLogLevelAndOrigins(t *testing.T) {
	t.Setenv("MARKETPLACES_JSON", "")
	t.Setenv("PUBLIC_MARKETPLACE_REPO", "org/repo")
	t.Setenv("AUTH_MODE", "disabled")
	t.Setenv("LOG_LEVEL", "debug")
	t.Setenv("ALLOWED_ORIGINS", "https://App.example.com, https://b.example.com")

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
	if cfg.LogLevel != slog.LevelDebug {
		t.Errorf("LogLevel = %v, want DEBUG", cfg.LogLevel)
	}
	if want := []string{"https://app.example.com", "https://b.example.com"}; !slices.Equal(cfg.AllowedOrigins, want) {
		t.Errorf("AllowedOrigins = %v, want %v", cfg.AllowedOrigins, want)
	}

	t.Setenv("LOG_LEVEL", "loud")
	if _, err := config.Load(); err == nil {
		t.Error("expected an error for an unknown LOG_LEVEL")
	}
}

func TestLoadGitLabSkipPrivate(t *testing.T) {
	t.Setenv("MARKETPLACES_JSON", "")
	t.Setenv("PUBLIC_MARKETPLACE_REPO", "org/repo")
	t.Setenv("AUTH_MODE", "disabled")

	for raw, want := range map[string]bool{"": false, "false": false, "true": true, "1": true} {
		t.Setenv("GITLAB_SKIP_PRIVATE", raw)

		cfg, err := config.Load()
		if err != nil {
			t.Fatalf("GITLAB_SKIP_PRIVATE=%q: %v", raw, err)
		}

		if cfg.GitLabSkipPrivate != want {
			t.Errorf("GITLAB_SKIP_PRIVATE=%q gives %v, want %v", raw, cfg.GitLabSkipPrivate, want)
		}
	}

	t.Setenv("GITLAB_SKIP_PRIVATE", "yes")

	if _, err := config.Load(); err == nil {
		t.Error("expected an error for an unreadable GITLAB_SKIP_PRIVATE")
	}
}

func TestLoadUsesGitLabTokenForOneHostOnly(t *testing.T) {
	const (
		first  = `{"id":"a","platform":"gitlab","host":"git.example.com","repo":"g/a"}`
		same   = `{"id":"b","platform":"gitlab","host":"GIT.example.com","repo":"g/b"}`
		other  = `{"id":"c","platform":"gitlab","host":"git.example.org","repo":"g/c"}`
		ownKey = `{"id":"c","platform":"gitlab","host":"git.example.org","repo":"g/c","token":"own-test"}`
	)

	cases := []struct {
		name, shared, json string
		wantTokens         []string // nil means Load must fail
	}{
		{"one host", "lab-test", first + "," + same, []string{"lab-test", "lab-test"}},
		{"second host without token", "lab-test", first + "," + other, nil},
		{"second host with its own token", "lab-test", first + "," + ownKey, []string{"lab-test", "own-test"}},
		{"no shared token", "", first + "," + other, []string{"", ""}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("MARKETPLACES_JSON", "["+tc.json+"]")
			t.Setenv("GITLAB_TOKEN", tc.shared)
			t.Setenv("AUTH_MODE", "disabled")

			cfg, err := config.Load()
			if tc.wantTokens == nil {
				if err == nil || !strings.Contains(err.Error(), "needs its own token") {
					t.Fatalf("error = %v, want a request for an own token", err)
				}

				return
			}
			if err != nil {
				t.Fatalf("Load() unexpected error: %v", err)
			}

			var got []string
			for _, mp := range cfg.Marketplaces {
				got = append(got, mp.Token)
			}
			if !slices.Equal(got, tc.wantTokens) {
				t.Fatalf("tokens = %q, want %q", got, tc.wantTokens)
			}
		})
	}
}

func TestLoadSignInDiscovery(t *testing.T) {
	const gitlabUserInfo = "https://git.example.com/oauth/userinfo"

	cases := []struct {
		name, publicURL, userInfo, issuer string
		wantIssuer, wantErr               string
	}{
		{"google by default", "https://skills.example.com/mcp", "", "", "https://accounts.google.com", ""},
		{"other provider", "https://skills.example.com/mcp", gitlabUserInfo, "https://git.example.com", "https://git.example.com", ""},
		{"other provider without issuer", "https://skills.example.com/mcp", gitlabUserInfo, "", "", "OAUTH_ISSUER_URL"},
		{"discovery not configured", "", gitlabUserInfo, "", "", ""},
		{"plain http", "http://skills.example.com/mcp", "", "", "", "MCP_PUBLIC_URL"},
		{"query", "https://skills.example.com/mcp?a=b", "", "", "", "MCP_PUBLIC_URL"},
		{"quote", `https://skills.example.com/m"cp`, "", "", "", "MCP_PUBLIC_URL"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("MARKETPLACES_JSON", "")
			t.Setenv("PUBLIC_MARKETPLACE_REPO", "org/repo")
			t.Setenv("AUTH_MODE", "oidc")
			t.Setenv("ALLOWED_EMAIL_DOMAINS", "example.com")
			t.Setenv("MCP_PUBLIC_URL", tc.publicURL)
			t.Setenv("OAUTH_USERINFO_URL", tc.userInfo)
			t.Setenv("OAUTH_ISSUER_URL", tc.issuer)

			cfg, err := config.Load()
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error = %v, want one naming %s", err, tc.wantErr)
				}

				return
			}
			if err != nil {
				t.Fatalf("Load() unexpected error: %v", err)
			}

			got := ""
			if cfg.PublicURL != nil {
				got = cfg.PublicURL.String()
			}
			if got != tc.publicURL || cfg.OAuthIssuerURL != tc.wantIssuer {
				t.Fatalf("public URL %q, issuer %q; want %q, %q", got, cfg.OAuthIssuerURL, tc.publicURL, tc.wantIssuer)
			}
		})
	}
}

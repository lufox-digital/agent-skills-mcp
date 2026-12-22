package config_test

import (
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

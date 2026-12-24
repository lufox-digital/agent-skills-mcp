package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// MarketplaceConfig describes one Git-backed Agent Skills marketplace catalog.
type MarketplaceConfig struct {
	ID       string `json:"id"`       // e.g. "public" or "internal"
	Platform string `json:"platform"` // "github" or "gitlab"
	Host     string `json:"host"`     // e.g. "github.com" or "git.example.com"
	Repo     string `json:"repo"`     // e.g. "org/skills-marketplace"
	Ref      string `json:"ref"`      // e.g. "main"
	Token    string `json:"token"`    // Optional for public GitHub, required for private repos
	Priority int    `json:"priority"` // Higher priority wins on skill name collisions
}

// Config holds all runtime configuration loaded from environment variables.
type Config struct {
	ListenAddr string
	LogLevel   slog.Level

	Marketplaces []MarketplaceConfig
	AllowedHosts map[string]struct{}

	GitLabSkipPrivate bool // leave out plugin repositories that are private projects

	SyncInterval    time.Duration
	SyncConcurrency int
	HTTPTimeout     time.Duration
	MaxArchiveBytes int64
	MaxFileBytes    int64

	AuthMode            string // "oidc" (default) or "disabled" (local dev only)
	OAuthUserInfoURL    string
	AllowedEmailDomains []string
	TokenCacheTTL       time.Duration
	AllowedOrigins      []string // browser origins accepted at /mcp
	PublicURL           *url.URL // address of the MCP endpoint as clients enter it
	OAuthIssuerURL      string   // authorization server announced to clients

	GitHubWebhookSecret string
	GitLabWebhookToken  string
}

const (
	googleUserInfoURL = "https://openidconnect.googleapis.com/v1/userinfo"
	googleIssuerURL   = "https://accounts.google.com"
)

// chatClientOrigins are the browser origins of the clients that MCP_PUBLIC_URL announces the sign-in to.
var chatClientOrigins = []string{"https://claude.ai", "https://claude.com", "https://chatgpt.com"}

// Load parses configuration from environment variables with secure defaults.
func Load() (Config, error) {
	cfg := Config{
		ListenAddr:          envOrDefault("LISTEN_ADDR", ":8080"),
		SyncInterval:        envDuration("SYNC_INTERVAL", 15*time.Minute),
		SyncConcurrency:     clampInt(envInt("SYNC_CONCURRENCY", 8), 1, 32),
		HTTPTimeout:         envDuration("HTTP_TIMEOUT", 20*time.Second),
		MaxArchiveBytes:     int64(clampInt(envInt("MAX_ARCHIVE_MB", 25), 1, 200)) * 1024 * 1024,
		MaxFileBytes:        int64(clampInt(envInt("MAX_FILE_KB", 512), 16, 4096)) * 1024,
		AuthMode:            strings.ToLower(envOrDefault("AUTH_MODE", "oidc")),
		OAuthUserInfoURL:    envOrDefault("OAUTH_USERINFO_URL", googleUserInfoURL),
		OAuthIssuerURL:      strings.TrimSpace(os.Getenv("OAUTH_ISSUER_URL")),
		AllowedEmailDomains: splitCSV(os.Getenv("ALLOWED_EMAIL_DOMAINS")),
		TokenCacheTTL:       envDuration("TOKEN_CACHE_TTL", 5*time.Minute),
		AllowedOrigins:      splitCSV(os.Getenv("ALLOWED_ORIGINS")),
		GitHubWebhookSecret: os.Getenv("GITHUB_WEBHOOK_SECRET"),
		GitLabWebhookToken:  os.Getenv("GITLAB_WEBHOOK_TOKEN"),
		AllowedHosts: map[string]struct{}{
			"github.com":                {},
			"api.github.com":            {},
			"codeload.github.com":       {},
			"raw.githubusercontent.com": {},
		},
	}

	if err := cfg.LogLevel.UnmarshalText([]byte(envOrDefault("LOG_LEVEL", "info"))); err != nil {
		return cfg, fmt.Errorf("invalid LOG_LEVEL: %w", err)
	}

	// A typo must not silently publish private projects, so an unreadable value is an error.
	skipPrivate, err := strconv.ParseBool(envOrDefault("GITLAB_SKIP_PRIVATE", "false"))
	if err != nil {
		return cfg, fmt.Errorf("invalid GITLAB_SKIP_PRIVATE: %w", err)
	}

	cfg.GitLabSkipPrivate = skipPrivate

	if err := loadMarketplaces(&cfg); err != nil {
		return cfg, err
	}

	if err := validateAuth(&cfg); err != nil {
		return cfg, err
	}

	return cfg, nil
}

func loadMarketplaces(cfg *Config) error {
	if rawJSON := strings.TrimSpace(os.Getenv("MARKETPLACES_JSON")); rawJSON != "" {
		if err := loadMarketplacesJSON(cfg, rawJSON); err != nil {
			return err
		}
	} else {
		loadMarketplacesEnv(cfg)
	}

	if len(cfg.Marketplaces) == 0 {
		return errors.New("at least one marketplace must be configured via " +
			"MARKETPLACES_JSON or PUBLIC_MARKETPLACE_REPO / INTERNAL_MARKETPLACE_REPO")
	}

	return nil
}

func loadMarketplacesJSON(cfg *Config, rawJSON string) error {
	var mps []MarketplaceConfig
	if err := json.Unmarshal([]byte(rawJSON), &mps); err != nil {
		return fmt.Errorf("invalid MARKETPLACES_JSON: %w", err)
	}

	seen := make(map[string]struct{}, len(mps))
	sharedTokenHost := "" // GitLab host that uses GITLAB_TOKEN

	for i := range mps {
		mp := normalizeMarketplace(mps[i])
		if mp.ID == "" || mp.Repo == "" || mp.Host == "" {
			return fmt.Errorf("MARKETPLACES_JSON[%d] requires id, host, and repo", i)
		}

		if mp.Platform != "github" && mp.Platform != "gitlab" {
			return fmt.Errorf("MARKETPLACES_JSON[%d] has unsupported platform %q", i, mp.Platform)
		}

		// Archives of the github platform always come from api.github.com, so a
		// token for another host must not be sent there.
		if mp.Platform == "github" && !strings.EqualFold(mp.Host, "github.com") {
			return fmt.Errorf("MARKETPLACES_JSON[%d]: platform github supports only host github.com, got %q", i, mp.Host)
		}

		if mp.Platform == "gitlab" && mps[i].Token == "" && mp.Token != "" {
			if sharedTokenHost != "" && !strings.EqualFold(sharedTokenHost, mp.Host) {
				return fmt.Errorf("MARKETPLACES_JSON[%d] needs its own token: GITLAB_TOKEN is already used for host %q", i, sharedTokenHost)
			}

			sharedTokenHost = mp.Host
		}

		if _, dup := seen[mp.ID]; dup {
			return fmt.Errorf("MARKETPLACES_JSON[%d] repeats id %q", i, mp.ID)
		}

		seen[mp.ID] = struct{}{}
		cfg.AllowedHosts[strings.ToLower(mp.Host)] = struct{}{}
		cfg.Marketplaces = append(cfg.Marketplaces, mp)
	}

	return nil
}

func loadMarketplacesEnv(cfg *Config) {
	if repo := strings.TrimSpace(os.Getenv("PUBLIC_MARKETPLACE_REPO")); repo != "" {
		cfg.Marketplaces = append(cfg.Marketplaces, MarketplaceConfig{
			ID:       "public",
			Platform: "github",
			Host:     "github.com",
			Repo:     strings.Trim(repo, "/"),
			Ref:      envOrDefault("PUBLIC_MARKETPLACE_REF", "main"),
			Token:    os.Getenv("GITHUB_TOKEN"),
			Priority: 10,
		})
	}

	host := cleanHost(os.Getenv("INTERNAL_GITLAB_HOST"))
	repo := strings.TrimSpace(os.Getenv("INTERNAL_MARKETPLACE_REPO"))
	if host != "" && repo != "" {
		cfg.AllowedHosts[strings.ToLower(host)] = struct{}{}
		cfg.Marketplaces = append(cfg.Marketplaces, MarketplaceConfig{
			ID:       "internal",
			Platform: "gitlab",
			Host:     host,
			Repo:     strings.Trim(repo, "/"),
			Ref:      envOrDefault("INTERNAL_MARKETPLACE_REF", "main"),
			Token:    os.Getenv("GITLAB_TOKEN"),
			Priority: 100,
		})
	}
}

func normalizeMarketplace(mp MarketplaceConfig) MarketplaceConfig {
	mp.ID = strings.ToLower(strings.TrimSpace(mp.ID))
	mp.Platform = strings.ToLower(strings.TrimSpace(mp.Platform))
	mp.Host = cleanHost(mp.Host)
	mp.Repo = strings.Trim(strings.TrimSpace(mp.Repo), "/")
	mp.Ref = strings.TrimSpace(mp.Ref)

	if mp.Ref == "" {
		mp.Ref = "main"
	}

	if mp.Platform == "github" && mp.Host == "" {
		mp.Host = "github.com"
	}

	if mp.Token == "" {
		switch mp.Platform {
		case "github":
			mp.Token = os.Getenv("GITHUB_TOKEN")
		case "gitlab":
			mp.Token = os.Getenv("GITLAB_TOKEN")
		}
	}

	return mp
}

func validateAuth(cfg *Config) error {
	switch cfg.AuthMode {
	case "oidc":
		u, err := url.Parse(cfg.OAuthUserInfoURL)
		if err != nil || u.Scheme != "https" || u.Host == "" {
			return fmt.Errorf("OAUTH_USERINFO_URL must be a valid https URL, got %q", cfg.OAuthUserInfoURL)
		}

		if len(cfg.AllowedEmailDomains) == 0 {
			return errors.New("ALLOWED_EMAIL_DOMAINS must not be empty when AUTH_MODE=oidc")
		}

		return validateDiscovery(cfg)
	case "disabled":
		return nil
	default:
		return fmt.Errorf("unsupported AUTH_MODE %q (expected 'oidc' or 'disabled')", cfg.AuthMode)
	}
}

// validateDiscovery checks the settings that clients use to find the sign-in page.
// Both URLs are published unchanged, because clients compare them as strings.
func validateDiscovery(cfg *Config) error {
	if cfg.OAuthIssuerURL == "" && cfg.OAuthUserInfoURL == googleUserInfoURL {
		cfg.OAuthIssuerURL = googleIssuerURL
	}

	raw := strings.TrimSpace(os.Getenv("MCP_PUBLIC_URL"))
	if raw == "" {
		return nil
	}

	publicURL, ok := parsePlainHTTPSURL(raw)
	if !ok {
		return fmt.Errorf("MCP_PUBLIC_URL must be an https URL without query or fragment, got %q", raw)
	}

	if _, ok := parsePlainHTTPSURL(cfg.OAuthIssuerURL); !ok {
		return fmt.Errorf("OAUTH_ISSUER_URL must be an https URL when MCP_PUBLIC_URL is set, got %q", cfg.OAuthIssuerURL)
	}

	cfg.PublicURL = publicURL
	cfg.AllowedOrigins = append(cfg.AllowedOrigins, chatClientOrigins...)

	return nil
}

// parsePlainHTTPSURL accepts only URLs that stay the same when they are parsed and printed.
func parsePlainHTTPSURL(raw string) (*url.URL, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || strings.ContainsAny(raw, "?#") || u.String() != raw {
		return nil, false
	}

	return u, true
}

func cleanHost(raw string) string {
	h := strings.TrimSpace(raw)
	h = strings.TrimPrefix(h, "https://")
	h = strings.TrimPrefix(h, "http://")

	return strings.Trim(h, "/")
}

func envOrDefault(key, fallback string) string {
	if v, ok := os.LookupEnv(key); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}

	return fallback
}

func envInt(key string, fallback int) int {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return fallback
	}

	n, err := strconv.Atoi(v)
	if err != nil {
		return fallback
	}

	return n
}

func clampInt(v, minVal, maxVal int) int {
	if v < minVal {
		return minVal
	}

	if v > maxVal {
		return maxVal
	}

	return v
}

func envDuration(key string, fallback time.Duration) time.Duration {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return fallback
	}

	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		return fallback
	}

	return d
}

func splitCSV(raw string) []string {
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))

	for _, p := range parts {
		p = strings.ToLower(strings.TrimSpace(p))
		if p != "" {
			out = append(out, p)
		}
	}

	return out
}

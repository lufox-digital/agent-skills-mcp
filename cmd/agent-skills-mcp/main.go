package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/lufox-digital/agent-skills-mcp/internal/auth"
	"github.com/lufox-digital/agent-skills-mcp/internal/config"
	"github.com/lufox-digital/agent-skills-mcp/internal/mcp"
	"github.com/lufox-digital/agent-skills-mcp/internal/store"
	mpsync "github.com/lufox-digital/agent-skills-mcp/internal/sync"
)

func main() {
	level := new(slog.LevelVar)
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: level}))

	cfg, err := config.Load()
	if err != nil {
		logger.Error("invalid configuration", "error", err)
		os.Exit(1)
	}

	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		if err := checkHealth(context.Background(), cfg.ListenAddr); err != nil {
			logger.Error("health check failed", "error", err)
			os.Exit(1)
		}

		return
	}

	level.Set(cfg.LogLevel)

	if cfg.AuthMode == "disabled" {
		logger.Warn("AUTH_MODE=disabled; do NOT use this in production")
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	st := store.New()
	syncer := mpsync.New(cfg, st, logger)

	syncer.SyncOnce(ctx)
	go syncer.RunPeriodic(ctx)

	mux := buildMux(ctx, cfg, st, syncer, logger)

	srv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    1 << 16,
	}

	go func() {
		logger.Info("agent-skills-mcp listening", "addr", cfg.ListenAddr, "auth_mode", cfg.AuthMode)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("http server error", "error", err)
			stop()
		}
	}()

	<-ctx.Done()
	logger.Info("shutting down gracefully")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		logger.Error("graceful shutdown failed", "error", err)
	}
}

func buildMux(
	appCtx context.Context,
	cfg config.Config,
	st *store.Store,
	syncer *mpsync.Syncer,
	logger *slog.Logger,
) *http.ServeMux {
	mux := http.NewServeMux()
	opts := auth.Options{
		Mode:           cfg.AuthMode,
		UserInfoURL:    cfg.OAuthUserInfoURL,
		AllowedDomains: cfg.AllowedEmailDomains,
		TTL:            cfg.TokenCacheTTL,
		HTTPTimeout:    cfg.HTTPTimeout,
		Logger:         logger,
	}

	if cfg.AuthMode == "oidc" && cfg.PublicURL != nil {
		metadata := auth.NewResourceMetadata(cfg.PublicURL, cfg.OAuthIssuerURL)
		opts.Metadata = metadata
		mux.Handle(auth.MetadataPath, metadata)
		mux.Handle(auth.MetadataPath+"/", metadata)
		logger.Info("announcing sign-in to MCP clients", "metadata_url", metadata.URL(), "issuer", cfg.OAuthIssuerURL)
	}

	verifier := auth.NewVerifier(opts)
	mux.Handle("/mcp", requireAllowedOrigin(cfg.AllowedOrigins, logger, verifier.Middleware(mcp.NewHandler(st))))
	mux.HandleFunc("/healthz", healthHandler(st))

	if cfg.GitHubWebhookSecret != "" {
		mux.HandleFunc("/webhooks/github", githubWebhookHandler(appCtx, cfg.GitHubWebhookSecret, syncer, logger))
		logger.Info("registered GitHub webhook endpoint", "path", "/webhooks/github")
	}

	if cfg.GitLabWebhookToken != "" {
		mux.HandleFunc("/webhooks/gitlab", gitlabWebhookHandler(appCtx, cfg.GitLabWebhookToken, syncer, logger))
		logger.Info("registered GitLab webhook endpoint", "path", "/webhooks/gitlab")
	}

	return mux
}

// requireAllowedOrigin rejects browser requests from unknown origins, which the MCP
// specification demands against DNS rebinding. Other clients send no Origin header.
func requireAllowedOrigin(allowed []string, logger *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if origin != "" && !slices.Contains(allowed, strings.ToLower(origin)) {
			logger.Warn("rejected request from an origin outside ALLOWED_ORIGINS", "origin", origin)
			http.Error(w, "origin not allowed", http.StatusForbidden)

			return
		}

		next.ServeHTTP(w, r)
	})
}

func healthHandler(st *store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.WriteHeader(http.StatusMethodNotAllowed)

			return
		}

		stats := st.Stats()
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusOK)

		if r.Method == http.MethodGet {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status":       "ok",
				"total_skills": stats.TotalSkills,
				"by_source":    stats.BySource,
				"last_sync_at": stats.LastSyncAt,
				"sync_errors":  len(stats.Errors),
			})
		}
	}
}

func githubWebhookHandler(appCtx context.Context, secret string, syncer *mpsync.Syncer, logger *slog.Logger) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)

			return
		}

		body, err := io.ReadAll(io.LimitReader(r.Body, 2<<20))
		if err != nil {
			http.Error(w, "unreadable body", http.StatusBadRequest)

			return
		}

		sigHeader := strings.TrimPrefix(r.Header.Get("X-Hub-Signature-256"), "sha256=")
		sigBytes, err := hex.DecodeString(sigHeader)
		if err != nil || len(sigBytes) != sha256.Size {
			http.Error(w, "invalid signature", http.StatusUnauthorized)

			return
		}

		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write(body)

		if !hmac.Equal(mac.Sum(nil), sigBytes) {
			http.Error(w, "invalid signature", http.StatusUnauthorized)

			return
		}

		syncer.TriggerAsync(appCtx, "github-webhook")
		logger.Info("accepted github webhook")
		w.WriteHeader(http.StatusAccepted)
	}
}

func gitlabWebhookHandler(appCtx context.Context, expectedToken string, syncer *mpsync.Syncer, logger *slog.Logger) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)

			return
		}

		got := r.Header.Get("X-Gitlab-Token")
		if len(got) != len(expectedToken) || subtle.ConstantTimeCompare([]byte(got), []byte(expectedToken)) != 1 {
			http.Error(w, "invalid token", http.StatusUnauthorized)

			return
		}

		syncer.TriggerAsync(appCtx, "gitlab-webhook")
		logger.Info("accepted gitlab webhook")
		w.WriteHeader(http.StatusAccepted)
	}
}

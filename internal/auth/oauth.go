package auth

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Identity represents a verified OAuth user.
type Identity struct {
	Email string
	Sub   string
}

type cachedEntry struct {
	identity  Identity
	expiresAt time.Time
}

// errUnavailable marks failures of the UserInfo endpoint that say nothing about the token.
var errUnavailable = errors.New("oidc userinfo endpoint unavailable")

// Options configures a Verifier.
type Options struct {
	Mode           string // "oidc" or "disabled"
	UserInfoURL    string
	AllowedDomains []string
	TTL            time.Duration
	HTTPTimeout    time.Duration
	Metadata       *ResourceMetadata // nil when sign-in discovery is not configured
	Logger         *slog.Logger
}

// Verifier validates OAuth 2.0 Bearer tokens against an OIDC UserInfo endpoint
// and enforces an email domain allowlist.
type Verifier struct {
	mode           string
	userInfoURL    string
	allowedDomains map[string]struct{}
	ttl            time.Duration
	client         *http.Client
	metadata       *ResourceMetadata
	logger         *slog.Logger

	mu    sync.RWMutex
	cache map[[32]byte]cachedEntry
}

// NewVerifier creates an OAuth Bearer token verifier.
func NewVerifier(opts Options) *Verifier {
	doms := make(map[string]struct{}, len(opts.AllowedDomains))

	for _, d := range opts.AllowedDomains {
		d = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(d), "@"))
		if d != "" {
			doms[d] = struct{}{}
		}
	}

	return &Verifier{
		mode:           opts.Mode,
		userInfoURL:    opts.UserInfoURL,
		allowedDomains: doms,
		ttl:            opts.TTL,
		client:         &http.Client{Timeout: opts.HTTPTimeout},
		metadata:       opts.Metadata,
		logger:         opts.Logger,
		cache:          make(map[[32]byte]cachedEntry),
	}
}

// Middleware wraps an http.Handler with OAuth 2.0 Bearer authentication.
func (v *Verifier) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if v.mode == "disabled" {
			next.ServeHTTP(w, r)

			return
		}

		token, ok := extractBearer(r.Header.Get("Authorization"))
		if !ok {
			w.Header().Set("WWW-Authenticate", v.challenge(`realm="agent-skills-mcp"`))
			http.Error(w, "missing or invalid Authorization header", http.StatusUnauthorized)

			return
		}

		if _, err := v.Verify(r.Context(), token); err != nil {
			v.logger.Warn("authentication failed", "error", err)

			// A 401 makes clients start a new sign-in, which cannot help here.
			if errors.Is(err, errUnavailable) {
				http.Error(w, "authentication service unavailable", http.StatusServiceUnavailable)

				return
			}

			w.Header().Set("WWW-Authenticate", v.challenge(`error="invalid_token"`))
			http.Error(w, "unauthorized", http.StatusUnauthorized)

			return
		}

		next.ServeHTTP(w, r)
	})
}

// challenge builds a WWW-Authenticate value that points clients to the sign-in metadata.
func (v *Verifier) challenge(params string) string {
	if v.metadata == nil {
		return "Bearer " + params
	}

	return fmt.Sprintf(`Bearer %s, resource_metadata=%q, scope=%q`, params, v.metadata.URL(), strings.Join(v.metadata.scopes, " "))
}

// Verify checks the SHA-256 token cache first, then validates the token via the OIDC UserInfo endpoint.
func (v *Verifier) Verify(ctx context.Context, token string) (Identity, error) {
	hash := sha256.Sum256([]byte(token))

	v.mu.RLock()
	if entry, ok := v.cache[hash]; ok && time.Now().Before(entry.expiresAt) {
		v.mu.RUnlock()

		return entry.identity, nil
	}
	v.mu.RUnlock()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, v.userInfoURL, http.NoBody)
	if err != nil {
		return Identity{}, err
	}

	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")

	resp, err := v.client.Do(req) //nolint:gosec // URL is validated as https in config.Load
	if err != nil {
		return Identity{}, fmt.Errorf("%w: %w", errUnavailable, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode >= http.StatusInternalServerError || resp.StatusCode == http.StatusTooManyRequests {
		return Identity{}, fmt.Errorf("%w: HTTP %d", errUnavailable, resp.StatusCode)
	}

	if resp.StatusCode != http.StatusOK {
		return Identity{}, fmt.Errorf("oidc userinfo returned HTTP %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return Identity{}, fmt.Errorf("%w: %w", errUnavailable, err)
	}

	id, err := v.parseIdentity(body)
	if err != nil {
		return Identity{}, err
	}

	v.putCache(hash, id)

	return id, nil
}

func (v *Verifier) parseIdentity(body []byte) (Identity, error) {
	var payload struct {
		Sub           string `json:"sub"`
		Email         string `json:"email"`
		EmailVerified any    `json:"email_verified"`
	}

	if err := json.Unmarshal(body, &payload); err != nil {
		return Identity{}, fmt.Errorf("decode userinfo: %w", err)
	}

	if !isEmailVerified(payload.EmailVerified) {
		return Identity{}, errors.New("email is not verified")
	}

	email := strings.ToLower(strings.TrimSpace(payload.Email))
	at := strings.LastIndexByte(email, '@')
	if at <= 0 || at+1 >= len(email) {
		return Identity{}, errors.New("invalid email in userinfo")
	}

	domain := email[at+1:]
	if _, allowed := v.allowedDomains[domain]; !allowed {
		return Identity{}, fmt.Errorf("email domain %q is not allowed", domain)
	}

	return Identity{Email: email, Sub: payload.Sub}, nil
}

func (v *Verifier) putCache(hash [32]byte, id Identity) {
	v.mu.Lock()
	defer v.mu.Unlock()

	if len(v.cache) > 2048 {
		now := time.Now()
		for k, val := range v.cache {
			if now.After(val.expiresAt) {
				delete(v.cache, k)
			}
		}
	}

	v.cache[hash] = cachedEntry{
		identity:  id,
		expiresAt: time.Now().Add(v.ttl),
	}
}

func extractBearer(header string) (string, bool) {
	if len(header) < 8 || !strings.EqualFold(header[:7], "Bearer ") {
		return "", false
	}

	tok := strings.TrimSpace(header[7:])

	return tok, tok != ""
}

func isEmailVerified(v any) bool {
	switch val := v.(type) {
	case bool:
		return val
	case string:
		return strings.EqualFold(val, "true")
	default:
		return false
	}
}

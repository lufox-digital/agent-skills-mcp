package auth_test

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/lufox-digital/agent-skills-mcp/internal/auth"
)

func TestOfflineAccessIsRequestedFromGoogleOnly(t *testing.T) {
	for issuer, want := range map[string]string{
		"https://accounts.google.com": "openid email offline_access",
		"https://git.example.com":     "openid email",
	} {
		t.Run(issuer, func(t *testing.T) {
			m := auth.NewResourceMetadata(&url.URL{Scheme: "https", Host: "skills.example.com", Path: "/mcp"}, issuer)

			rec := httptest.NewRecorder()
			m.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, auth.MetadataPath+"/mcp", nil))

			var doc struct {
				Scopes []string `json:"scopes_supported"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
				t.Fatalf("decode %q: %v", rec.Body, err)
			}
			if got := strings.Join(doc.Scopes, " "); got != want {
				t.Errorf("scopes_supported = %q, want %q", got, want)
			}

			v := auth.NewVerifier(auth.Options{Mode: "oidc", Metadata: m, Logger: slog.New(slog.DiscardHandler)})
			rec = httptest.NewRecorder()
			v.Middleware(http.NotFoundHandler()).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/mcp", nil))

			if got := rec.Header().Get("WWW-Authenticate"); !strings.HasSuffix(got, `, scope="`+want+`"`) {
				t.Errorf("WWW-Authenticate = %q, want scope %q", got, want)
			}
		})
	}
}

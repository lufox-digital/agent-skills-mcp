package auth

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
)

// MetadataPath is the well-known path of the protected resource metadata (RFC 9728).
const MetadataPath = "/.well-known/oauth-protected-resource"

// googleIssuer is the authorization server that needs the offline_access scope.
const googleIssuer = "https://accounts.google.com"

// ResourceMetadata tells MCP clients which authorization server issues tokens for this server.
type ResourceMetadata struct {
	resource string
	issuer   string
	scopes   []string
	path     string // path of the resource, without a trailing slash
	url      string
}

// NewResourceMetadata describes the MCP endpoint at publicURL, whose tokens come from issuer.
func NewResourceMetadata(publicURL *url.URL, issuer string) *ResourceMetadata {
	path := strings.TrimSuffix(publicURL.EscapedPath(), "/")

	// The UserInfo endpoint returns a verified email for these two scopes.
	scopes := []string{"openid", "email"}

	// MCP leaves offline_access to the metadata of the authorization server. Google does not
	// list it there, but issues refresh tokens only on request, and access tokens last one hour.
	if issuer == googleIssuer {
		scopes = append(scopes, "offline_access")
	}

	return &ResourceMetadata{
		resource: publicURL.String(),
		issuer:   issuer,
		scopes:   scopes,
		path:     path,
		url:      publicURL.Scheme + "://" + publicURL.Host + MetadataPath + path,
	}
}

// URL returns the address of the metadata document. RFC 9728 places the well-known path
// between the host and the path of the resource.
func (m *ResourceMetadata) URL() string {
	return m.url
}

// ServeHTTP serves the document at the well-known path, with and without the resource path.
func (m *ResourceMetadata) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	suffix := strings.TrimPrefix(r.URL.EscapedPath(), MetadataPath)
	if suffix != "" && suffix != m.path {
		http.NotFound(w, r)

		return
	}

	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		w.WriteHeader(http.StatusMethodNotAllowed)

		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"resource":                 m.resource,
		"authorization_servers":    []string{m.issuer},
		"scopes_supported":         m.scopes,
		"bearer_methods_supported": []string{"header"},
		"resource_name":            "Agent Skills",
	})
}

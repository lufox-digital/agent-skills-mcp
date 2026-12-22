package sync

import (
	"encoding/json"
	"fmt"
	"net/url"
	"path"
	"strings"

	"github.com/lufox-digital/agent-skills-mcp/internal/store"
)

// MarketplaceManifest represents .claude-plugin/marketplace.json or .agents/plugins/marketplace.json.
type MarketplaceManifest struct {
	Name        string        `json:"name"`
	Description string        `json:"description"`
	Plugins     []PluginEntry `json:"plugins"`
}

// PluginEntry is a single catalog entry in marketplace.json.
type PluginEntry struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Category    string          `json:"category"`
	RawSource   json.RawMessage `json:"source"`
}

// ResolvedSource describes where to fetch a plugin's files.
type ResolvedSource struct {
	Kind    string // "relative", "github", "gitlab"
	Host    string
	Repo    string
	Ref     string
	RelPath string
	RepoURL string
}

type objectSource struct {
	Source string `json:"source"`
	Repo   string `json:"repo"`
	URL    string `json:"url"`
	Ref    string `json:"ref"`
}

// ResolveSource normalizes Claude Code / Agent Skills marketplace source definitions:
//  1. String relative path: "./plugins/my-skill"
//  2. GitHub object: {"source": "github", "repo": "org/my-skill"}
//  3. URL object: {"source": "url", "url": "https://git.example.com/group/my-skill.git"}
func ResolveSource(raw json.RawMessage, parentPlatform, parentHost, parentRepo string) (ResolvedSource, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return ResolvedSource{}, fmt.Errorf("empty plugin source")
	}

	if strings.HasPrefix(trimmed, "\"") {
		var rel string
		if err := json.Unmarshal(raw, &rel); err != nil {
			return ResolvedSource{}, err
		}

		// "." and "./" name the repository root, which is the empty prefix.
		rel = strings.Trim(strings.TrimSpace(rel), "/")
		if path.Clean(rel) == "." {
			rel = ""
		} else if rel = store.CleanRelPath(rel); rel == "" {
			return ResolvedSource{}, fmt.Errorf("relative source %s leaves the repository", trimmed)
		}

		return ResolvedSource{
			Kind:    "relative",
			Host:    parentHost,
			Repo:    parentRepo,
			RelPath: rel,
			RepoURL: fmt.Sprintf("https://%s/%s", parentHost, parentRepo),
		}, nil
	}

	var obj objectSource
	if err := json.Unmarshal(raw, &obj); err != nil {
		return ResolvedSource{}, fmt.Errorf("decode source object: %w", err)
	}

	return resolveObjectSource(obj, parentPlatform, parentHost)
}

func resolveObjectSource(obj objectSource, parentPlatform, parentHost string) (ResolvedSource, error) {
	switch strings.ToLower(strings.TrimSpace(obj.Source)) {
	case "github":
		repo := strings.Trim(strings.TrimSuffix(strings.TrimSpace(obj.Repo), ".git"), "/")
		if repo == "" {
			return ResolvedSource{}, fmt.Errorf("github source missing repo")
		}

		return ResolvedSource{
			Kind:    "github",
			Host:    "github.com",
			Repo:    repo,
			Ref:     strings.TrimSpace(obj.Ref),
			RepoURL: "https://github.com/" + repo,
		}, nil

	case "url":
		u, err := url.Parse(strings.TrimSpace(obj.URL))
		if err != nil || u.Scheme != "https" || u.Host == "" {
			return ResolvedSource{}, fmt.Errorf("invalid https url source %q", obj.URL)
		}

		repo := strings.Trim(strings.TrimSuffix(u.Path, ".git"), "/")
		if repo == "" {
			return ResolvedSource{}, fmt.Errorf("empty repo path in url %q", obj.URL)
		}

		host := strings.ToLower(u.Host)
		kind := "gitlab"
		if host == "github.com" {
			kind = "github"
		}

		return ResolvedSource{
			Kind:    kind,
			Host:    host,
			Repo:    repo,
			Ref:     strings.TrimSpace(obj.Ref),
			RepoURL: fmt.Sprintf("https://%s/%s", host, repo),
		}, nil

	default:
		if obj.Repo != "" {
			repo := strings.Trim(strings.TrimSuffix(strings.TrimSpace(obj.Repo), ".git"), "/")

			return ResolvedSource{
				Kind:    parentPlatform,
				Host:    parentHost,
				Repo:    repo,
				Ref:     strings.TrimSpace(obj.Ref),
				RepoURL: fmt.Sprintf("https://%s/%s", parentHost, repo),
			}, nil
		}

		return ResolvedSource{}, fmt.Errorf("unsupported source type %q", obj.Source)
	}
}

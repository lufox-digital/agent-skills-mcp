package sync_test

import (
	"encoding/json"
	"testing"

	mpsync "github.com/lufox-digital/agent-skills-mcp/internal/sync"
)

func TestResolveSourceSSHURL(t *testing.T) {
	t.Parallel()

	want := mpsync.ResolvedSource{
		Kind:    "gitlab",
		Host:    "git.example.com",
		Repo:    "coding-ai/sales-mail-skill",
		RepoURL: "https://git.example.com/coding-ai/sales-mail-skill",
	}

	tests := map[string]struct {
		url  string
		want mpsync.ResolvedSource
	}{
		"scp form":           {url: "git@git.example.com:coding-ai/sales-mail-skill.git", want: want},
		"scp form, any case": {url: "git@Git.Example.com:coding-ai/sales-mail-skill.git", want: want},
		"scp form, rooted":   {url: "git@git.example.com:/coding-ai/sales-mail-skill.git", want: want},
		"ssh scheme":         {url: "ssh://git@git.example.com/coding-ai/sales-mail-skill.git", want: want},
		"ssh scheme, port":   {url: "ssh://git@git.example.com:3991/coding-ai/sales-mail-skill.git", want: want},
		"github": {
			url: "git@github.com:org/skill.git",
			want: mpsync.ResolvedSource{
				Kind: "github", Host: "github.com", Repo: "org/skill", RepoURL: "https://github.com/org/skill",
			},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			got, err := mpsync.ResolveSource(sourceObject(t, tt.url), "gitlab", "git.example.com", "coding-ai/marketplace")
			if err != nil {
				t.Fatalf("ResolveSource(%q): %v", tt.url, err)
			}

			if got != tt.want {
				t.Errorf("ResolveSource(%q) = %+v, want %+v", tt.url, got, tt.want)
			}
		})
	}
}

func TestResolveSourceRejectsUnusableURL(t *testing.T) {
	t.Parallel()

	for _, raw := range []string{
		"http://git.example.com/group/skill.git",
		"file:///etc/passwd",
		"git@git.example.com:",
		"git@:group/skill.git",
		"git@evil.example/x:group/skill.git",
		"git@git.example.com",
		"group/skill:main",
		"ssh:///group/skill.git",
		"ssh://git@git.example.com",
	} {
		if got, err := mpsync.ResolveSource(sourceObject(t, raw), "gitlab", "git.example.com", "g/m"); err == nil {
			t.Errorf("ResolveSource(%q) = %+v, want an error", raw, got)
		}
	}
}

func sourceObject(t *testing.T, rawURL string) json.RawMessage {
	t.Helper()

	raw, err := json.Marshal(map[string]string{"source": "url", "url": rawURL})
	if err != nil {
		t.Fatal(err)
	}

	return raw
}

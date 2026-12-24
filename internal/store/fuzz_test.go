package store

import (
	"path"
	"path/filepath"
	"testing"
)

// FuzzCleanRelPath checks that no input yields a path outside the skill directory.
func FuzzCleanRelPath(f *testing.F) {
	for _, seed := range []string{
		"references/guide.md", "./a//b", "a/../../b", "..", "../x", "/etc/passwd",
		"a\\..\\..\\b", " ../x", " /x", "...", "a/..", "",
	} {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, raw string) {
		got := CleanRelPath(raw)
		if got == "" {
			return
		}

		if !filepath.IsLocal(got) {
			t.Errorf("CleanRelPath(%q) = %q leaves the directory", raw, got)
		}

		if path.Clean(got) != got {
			t.Errorf("CleanRelPath(%q) = %q is not normalized", raw, got)
		}
	})
}

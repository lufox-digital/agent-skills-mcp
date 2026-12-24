package sync

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

// FuzzParseFrontmatter checks that Windows line endings do not change the result.
func FuzzParseFrontmatter(f *testing.F) {
	for _, seed := range []string{
		"---\nname: a\ndescription: b\n---\n# Body\n",
		"---\nname: \"a \\\"b\\\"\"\ndescription: 'it''s'\n---\n",
		"---\ndescription: >-\n  one\n  two\n\nname: a\n---\n",
		"---\ndescription: |2+\n---",
		"---\nname: a",
		"---\n:\n---\n",
		"---\nname: \"\n---\n",
		"",
	} {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, content string) {
		got := ParseFrontmatter(content)

		if strings.Contains(content, "\r") {
			return
		}

		if crlf := ParseFrontmatter(strings.ReplaceAll(content, "\n", "\r\n")); crlf != got {
			t.Errorf("with CRLF = %+v, with LF = %+v", crlf, got)
		}
	})
}

// FuzzParseFrontmatterQuoted checks that quoted values come back unchanged.
func FuzzParseFrontmatterQuoted(f *testing.F) {
	f.Add("my-skill", "Use when: a \"quoted\" # value\nhas two lines")
	f.Add("---", " leading and trailing ")
	f.Add("", "'")

	f.Fuzz(func(t *testing.T, name, description string) {
		if !utf8.ValidString(name) || !utf8.ValidString(description) {
			return
		}

		quotedName, err := json.Marshal(name)
		if err != nil {
			t.Fatal(err)
		}

		quotedDescription, err := json.Marshal(description)
		if err != nil {
			t.Fatal(err)
		}

		content := "---\nname: " + string(quotedName) + "\ndescription: " + string(quotedDescription) + "\n---\n"
		want := Frontmatter{Name: name, Description: description}

		if got := ParseFrontmatter(content); got != want {
			t.Errorf("ParseFrontmatter(%q) = %+v, want %+v", content, got, want)
		}
	})
}

// FuzzResolveSource checks that a relative plugin source stays inside its repository.
func FuzzResolveSource(f *testing.F) {
	for _, seed := range []string{
		`"./plugins/my-skill"`, `"./"`, `"../other"`, `"a/../../b"`, `"/etc"`, `null`, `[]`, `{}`,
		`{"source":"github","repo":"org/my-skill"}`,
		`{"source":"url","url":"https://git.example.com/group/my-skill.git"}`,
		`{"source":"url","url":"git@git.example.com:group/my-skill.git"}`,
	} {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, raw string) {
		got, err := ResolveSource([]byte(raw), "gitlab", "git.example.com", "group/marketplace")
		if err != nil {
			return
		}

		if got.Kind == "relative" && got.RelPath != "" && !filepath.IsLocal(got.RelPath) {
			t.Errorf("ResolveSource(%q).RelPath = %q leaves the repository", raw, got.RelPath)
		}

		if got.Kind != "relative" && (got.Host == "" || got.Repo == "") {
			t.Errorf("ResolveSource(%q) = %+v without host or repository", raw, got)
		}
	})
}

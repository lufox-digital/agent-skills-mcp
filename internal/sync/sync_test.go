package sync_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"testing"

	mpsync "github.com/lufox-digital/agent-skills-mcp/internal/sync"
)

func TestParseFrontmatter(t *testing.T) {
	md := "---\nname: typo3-conformance\ndescription: >-\n  Evaluate TYPO3 extensions\n  against standards.\n---\n# Body\n"
	fm := mpsync.ParseFrontmatter(md)
	if fm.Name != "typo3-conformance" {
		t.Fatalf("Name = %q, want typo3-conformance", fm.Name)
	}
	if fm.Description != "Evaluate TYPO3 extensions against standards." {
		t.Fatalf("Description = %q", fm.Description)
	}
}

func TestResolveSourceVariants(t *testing.T) {
	rel, err := mpsync.ResolveSource(json.RawMessage(`"./skills/demo"`), "gitlab", "git.example.com", "grp/mp")
	if err != nil || rel.Kind != "relative" || rel.RelPath != "skills/demo" {
		t.Fatalf("relative failed: %+v, err=%v", rel, err)
	}

	gh, err := mpsync.ResolveSource(json.RawMessage(`{"source":"github","repo":"lufox-digital/jira-skill"}`), "github", "github.com", "org/mp")
	if err != nil || gh.Kind != "github" || gh.Repo != "lufox-digital/jira-skill" {
		t.Fatalf("github failed: %+v, err=%v", gh, err)
	}

	gl, err := mpsync.ResolveSource(json.RawMessage(`{"source":"url","url":"https://git.example.com/team/skill.git"}`), "gitlab", "git.example.com", "grp/mp")
	if err != nil || gl.Kind != "gitlab" || gl.Host != "git.example.com" || gl.Repo != "team/skill" {
		t.Fatalf("gitlab url failed: %+v, err=%v", gl, err)
	}

	if _, err := mpsync.ResolveSource(json.RawMessage(`{"source":"url","url":"http://insecure.example.com/a/b.git"}`), "gitlab", "git.example.com", "grp/mp"); err == nil {
		t.Fatal("expected non-https url to be rejected")
	}
}

func TestUnpackTarGzAndExtractMultiSkill(t *testing.T) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)

	addFile := func(name, content string) {
		hdr := &tar.Header{Name: name, Mode: 0o644, Size: int64(len(content)), Typeflag: tar.TypeReg}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}

	addFile("repo-main/skills/jira-communication/SKILL.md", "---\nname: jira-communication\ndescription: Jira REST API ops\n---\n# Jira")
	addFile("repo-main/skills/jira-communication/references/api.md", "API docs")
	addFile("repo-main/skills/jira-syntax/SKILL.md", "---\nname: jira-syntax\ndescription: Jira wiki markup\n---\n# Syntax")
	addFile("repo-main/../../evil.txt", "should be skipped")

	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}

	files, err := mpsync.UnpackTarGz(&buf, 1024*1024, 64*1024)
	if err != nil {
		t.Fatalf("UnpackTarGz error: %v", err)
	}
	if _, exists := files["evil.txt"]; exists {
		t.Fatal("expected path traversal file to be rejected")
	}

	skills := mpsync.ExtractSkillsFromFiles(files, "public", 10, "jira", "workflow", "fallback", "https://github.com/org/jira-skill")
	if len(skills) != 2 {
		t.Fatalf("expected 2 extracted skills, got %d", len(skills))
	}
	if skills[0].ID != "public/jira-communication" || len(skills[0].FileList) != 1 || skills[0].FileList[0] != "references/api.md" {
		t.Fatalf("unexpected first skill: %+v", skills[0])
	}
}

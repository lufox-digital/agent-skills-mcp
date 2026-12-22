package store_test

import (
	"testing"
	"time"

	"github.com/lufox-digital/agent-skills-mcp/internal/store"
)

func TestStoreSearchAndPriorityOverride(t *testing.T) {
	st := store.New()
	st.Replace([]*store.Skill{
		{
			ID:          "public/typo3-conformance",
			Name:        "typo3-conformance",
			Description: "Evaluate TYPO3 extensions for conformance to official coding standards.",
			Category:    "development",
			Source:      "public",
			Priority:    10,
			Package:     "typo3-conformance",
			SkillMD:     "# TYPO3 Conformance\nFollow PSR-12.",
			Files: map[string]string{
				"references/rules.md": "Rule 1: Use DI.",
			},
			FileList: []string{"references/rules.md"},
		},
		{
			ID:          "internal/typo3-conformance",
			Name:        "typo3-conformance",
			Description: "Internal TYPO3 conformance overrides.",
			Category:    "development",
			Source:      "internal",
			Priority:    100,
			Package:     "typo3-conformance",
			SkillMD:     "# Internal TYPO3 Conformance\nOrg-specific checks.",
		},
	}, store.SyncStats{LastSyncAt: time.Now().UTC(), TotalSkills: 2})

	hits := st.Search("typo3 conformance", "", 10)
	if len(hits) != 2 {
		t.Fatalf("expected 2 hits, got %d", len(hits))
	}
	if hits[0].Source != "internal" {
		t.Fatalf("expected higher-priority internal skill first, got %s", hits[0].Source)
	}

	sk, ok := st.Get("typo3-conformance")
	if !ok || sk.Source != "internal" {
		t.Fatalf("expected internal override on short name lookup, got %+v", sk)
	}

	pub, ok := st.Get("public/typo3-conformance")
	if !ok || pub.Source != "public" {
		t.Fatalf("expected public skill on explicit ID lookup, got %+v", pub)
	}

	content, ok := st.GetFile("public/typo3-conformance", "references/rules.md")
	if !ok || content != "Rule 1: Use DI." {
		t.Fatalf("expected supporting file content, got %q (ok=%v)", content, ok)
	}

	if _, ok := st.GetFile("public/typo3-conformance", "../../etc/passwd"); ok {
		t.Fatal("expected path traversal to be rejected")
	}
}

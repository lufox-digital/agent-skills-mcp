package mcp_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/lufox-digital/agent-skills-mcp/internal/mcp"
	"github.com/lufox-digital/agent-skills-mcp/internal/store"
)

func TestMCPInitializeNotificationAndTools(t *testing.T) {
	st := store.New()
	st.Replace([]*store.Skill{
		{
			ID:          "public/peer-qa-review",
			Name:        "peer-qa-review",
			Description: "Round-1 IT QA peer-review runbook.",
			Category:    "workflow",
			Source:      "public",
			Priority:    10,
			Package:     "peer-qa-review",
			SkillMD:     "---\nname: peer-qa-review\n---\n# Peer QA Review\nChecklist...",
			Files: map[string]string{
				"references/checklist.md": "Item 1",
			},
			FileList: []string{"references/checklist.md"},
		},
	}, store.SyncStats{LastSyncAt: time.Now().UTC(), TotalSkills: 1})

	h := mcp.NewHandler(st)

	// 1. initialize
	rec := postRPC(t, h, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`)
	if rec.Code != http.StatusOK || rec.Header().Get("MCP-Protocol-Version") != mcp.ProtocolVersion {
		t.Fatalf("initialize failed: status=%d header=%q", rec.Code, rec.Header().Get("MCP-Protocol-Version"))
	}

	// 2. notification -> 202 Accepted
	rec = postRPC(t, h, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("notification status = %d, want 202", rec.Code)
	}

	// 3. tools/list
	rec = postRPC(t, h, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"search_skills"`) {
		t.Fatalf("tools/list unexpected body: %s", rec.Body.String())
	}

	// 4. search_skills
	rec = postRPC(t, h, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"search_skills","arguments":{"query":"peer qa"}}}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "public/peer-qa-review") {
		t.Fatalf("search_skills unexpected body: %s", rec.Body.String())
	}

	// 5. get_skill
	rec = postRPC(t, h, `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"get_skill","arguments":{"skill_id":"public/peer-qa-review"}}}`)
	var resp struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.Result.IsError || len(resp.Result.Content) == 0 || !strings.Contains(resp.Result.Content[0].Text, "# Peer QA Review") {
		t.Fatalf("unexpected get_skill result: %+v", resp)
	}

	// 6. get_skill_file
	rec = postRPC(t, h, `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"get_skill_file","arguments":{"skill_id":"public/peer-qa-review","path":"references/checklist.md"}}}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Item 1") {
		t.Fatalf("get_skill_file unexpected body: %s", rec.Body.String())
	}
}

func postRPC(t *testing.T, h http.Handler, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	return rec
}

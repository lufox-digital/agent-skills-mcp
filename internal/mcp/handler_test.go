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

func TestTransportRejectsInvalidRequests(t *testing.T) {
	h := mcp.NewHandler(store.New())

	cases := []struct {
		name     string
		method   string
		body     string
		wantCode int
		wantRPC  int
	}{
		{"delete ends session", http.MethodDelete, "", http.StatusNoContent, 0},
		{"get is not supported", http.MethodGet, "", http.StatusMethodNotAllowed, 0},
		{"malformed JSON", http.MethodPost, "{", http.StatusBadRequest, -32700},
		{"wrong JSON-RPC version", http.MethodPost, `{"jsonrpc":"1.0","id":1,"method":"ping"}`, http.StatusBadRequest, -32600},
		{"missing method", http.MethodPost, `{"jsonrpc":"2.0","id":1}`, http.StatusBadRequest, -32600},
		{"oversized body", http.MethodPost, strings.Repeat(" ", 1<<20+1), http.StatusRequestEntityTooLarge, -32600},
		{"unknown method", http.MethodPost, `{"jsonrpc":"2.0","id":1,"method":"nope"}`, http.StatusOK, -32601},
		{"invalid call params", http.MethodPost, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":[]}`, http.StatusOK, -32602},
		{"ping", http.MethodPost, `{"jsonrpc":"2.0","id":1,"method":"ping"}`, http.StatusOK, 0},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(tc.method, "/mcp", strings.NewReader(tc.body)))
			if rec.Code != tc.wantCode {
				t.Fatalf("status = %d, want %d", rec.Code, tc.wantCode)
			}

			var resp struct {
				Error struct {
					Code int `json:"code"`
				} `json:"error"`
			}
			if rec.Body.Len() > 0 {
				if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
					t.Fatalf("decode response: %v", err)
				}
			}
			if resp.Error.Code != tc.wantRPC {
				t.Fatalf("JSON-RPC error code = %d, want %d", resp.Error.Code, tc.wantRPC)
			}
		})
	}
}

func TestBatchRequests(t *testing.T) {
	h := mcp.NewHandler(store.New())
	ping := `{"jsonrpc":"2.0","id":1,"method":"ping"}`
	note := `{"jsonrpc":"2.0","method":"notifications/initialized"}`

	cases := []struct {
		name     string
		body     string
		wantCode int
		wantBody string
	}{
		{
			"one response per request", " [" + ping + "," + note + `,{"jsonrpc":"2.0","id":"b","method":"nope"}]`, http.StatusOK,
			`[{"jsonrpc":"2.0","id":1,"result":{}},{"jsonrpc":"2.0","id":"b","error":{"code":-32601,"message":"method \"nope\" not found"}}]`,
		},
		{
			"invalid message next to a valid one", "[1," + ping + "]", http.StatusOK,
			`[{"jsonrpc":"2.0","error":{"code":-32700,"message":"invalid JSON-RPC payload"}},{"jsonrpc":"2.0","id":1,"result":{}}]`,
		},
		{"only notifications", "[" + note + "]", http.StatusAccepted, ""},
		{
			"empty", "[]", http.StatusBadRequest,
			`{"jsonrpc":"2.0","error":{"code":-32600,"message":"batch must hold 1 to 50 messages"}}`,
		},
		{
			"too many messages", "[" + strings.Repeat(ping+",", 50) + ping + "]", http.StatusBadRequest,
			`{"jsonrpc":"2.0","error":{"code":-32600,"message":"batch must hold 1 to 50 messages"}}`,
		},
		{
			"malformed", "[" + ping, http.StatusBadRequest,
			`{"jsonrpc":"2.0","error":{"code":-32700,"message":"invalid JSON-RPC payload"}}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := postRPC(t, h, tc.body)
			if got := strings.TrimSpace(rec.Body.String()); rec.Code != tc.wantCode || got != tc.wantBody {
				t.Fatalf("got %d %s\nwant %d %s", rec.Code, got, tc.wantCode, tc.wantBody)
			}
		})
	}
}

func TestToolCallResults(t *testing.T) {
	st := store.New()
	st.Replace([]*store.Skill{
		{ID: "public/a", Name: "a", Source: "public", Category: "security"},
		{ID: "internal/b", Name: "b", Source: "internal", Category: "devops"},
	}, store.SyncStats{TotalSkills: 2})
	h := mcp.NewHandler(st)

	cases := []struct {
		name      string
		call      string
		wantError bool
		wantText  string
		notText   string
	}{
		{"list without arguments", `{"name":"list_skills"}`, false, `"count": 2`, ""},
		{"list by source", `{"name":"list_skills","arguments":{"source":"internal"}}`, false, "internal/b", "public/a"},
		{"list by category", `{"name":"list_skills","arguments":{"category":"security"}}`, false, "public/a", "internal/b"},
		{"list with invalid arguments", `{"name":"list_skills","arguments":[]}`, true, "invalid arguments for list_skills", ""},
		{"search with invalid arguments", `{"name":"search_skills","arguments":[]}`, true, "invalid arguments for search_skills", ""},
		{"get without id", `{"name":"get_skill","arguments":{}}`, true, "missing required parameter 'skill_id'", ""},
		{"get unknown skill", `{"name":"get_skill","arguments":{"skill_id":"x"}}`, true, `skill "x" not found`, ""},
		{"file without path", `{"name":"get_skill_file","arguments":{"skill_id":"a"}}`, true, "missing required parameters", ""},
		{"unknown file", `{"name":"get_skill_file","arguments":{"skill_id":"a","path":"x.md"}}`, true, `file "x.md" not found`, ""},
		{"unknown tool", `{"name":"drop_skills"}`, true, `unknown tool "drop_skills"`, ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := postRPC(t, h, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":`+tc.call+`}`)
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
			if len(resp.Result.Content) != 1 {
				t.Fatalf("content = %+v, want one item", resp.Result.Content)
			}
			text := resp.Result.Content[0].Text
			if resp.Result.IsError != tc.wantError || !strings.Contains(text, tc.wantText) {
				t.Fatalf("isError = %v, text = %q; want isError = %v, text containing %q", resp.Result.IsError, text, tc.wantError, tc.wantText)
			}
			if tc.notText != "" && strings.Contains(text, tc.notText) {
				t.Fatalf("text %q must not contain %q", text, tc.notText)
			}
		})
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

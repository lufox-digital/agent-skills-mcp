package mcp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/lufox-digital/agent-skills-mcp/internal/store"
)

const (
	ProtocolVersion = "2025-03-26"
	ServerName      = "agent-skills-mcp"
	ServerVersion   = "1.0.0"
	maxRequestBytes = 1 << 20 // 1 MiB
	maxBatchSize    = 50
)

// Handler implements the MCP StreamableHTTP transport (JSON-RPC 2.0 over HTTP POST).
type Handler struct {
	store *store.Store
}

// NewHandler creates an MCP StreamableHTTP handler backed by the given skill store.
func NewHandler(st *store.Store) *Handler {
	return &Handler{store: st}
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type toolDefinition struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
	Annotations map[string]any `json:"annotations,omitempty"`
}

type toolCallParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

type toolContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type toolResult struct {
	Content []toolContent `json:"content"`
	IsError bool          `json:"isError,omitempty"`
}

// ServeHTTP handles MCP StreamableHTTP requests at /mcp.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("MCP-Protocol-Version", ProtocolVersion)

	switch r.Method {
	case http.MethodDelete:
		w.WriteHeader(http.StatusNoContent)

		return
	case http.MethodPost:
		// Handled below.
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)

		return
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBytes))
	if err != nil {
		writeJSON(w, http.StatusRequestEntityTooLarge, rpcResponse{
			JSONRPC: "2.0",
			Error:   &rpcError{Code: -32600, Message: "request body too large or unreadable"},
		})

		return
	}

	if bytes.HasPrefix(bytes.TrimSpace(body), []byte("[")) {
		h.serveBatch(w, body)

		return
	}

	status, resp := h.handleMessage(body)
	if status == http.StatusAccepted {
		w.WriteHeader(status)

		return
	}

	writeJSON(w, status, resp)
}

// serveBatch answers a JSON-RPC batch with one response per request.
func (h *Handler) serveBatch(w http.ResponseWriter, body []byte) {
	var messages []json.RawMessage
	if err := json.Unmarshal(body, &messages); err != nil {
		writeJSON(w, http.StatusBadRequest, errResponse(nil, -32700, "invalid JSON-RPC payload"))

		return
	}

	if len(messages) == 0 || len(messages) > maxBatchSize {
		writeJSON(w, http.StatusBadRequest, errResponse(nil, -32600, fmt.Sprintf("batch must hold 1 to %d messages", maxBatchSize)))

		return
	}

	responses := make([]rpcResponse, 0, len(messages))

	for _, msg := range messages {
		if status, resp := h.handleMessage(msg); status != http.StatusAccepted {
			responses = append(responses, resp)
		}
	}

	if len(responses) == 0 {
		w.WriteHeader(http.StatusAccepted)

		return
	}

	writeJSON(w, http.StatusOK, responses)
}

// handleMessage processes one JSON-RPC message. Status 202 marks a notification, which has no response.
func (h *Handler) handleMessage(body []byte) (int, rpcResponse) {
	var req rpcRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return http.StatusBadRequest, errResponse(nil, -32700, "invalid JSON-RPC payload")
	}

	if req.JSONRPC != "2.0" || req.Method == "" {
		return http.StatusBadRequest, errResponse(req.ID, -32600, "invalid JSON-RPC 2.0 request")
	}

	if len(req.ID) == 0 || string(req.ID) == "null" {
		return http.StatusAccepted, rpcResponse{}
	}

	return http.StatusOK, h.dispatch(req)
}

func errResponse(id json.RawMessage, code int, msg string) rpcResponse {
	return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: code, Message: msg}}
}

func (h *Handler) dispatch(req rpcRequest) rpcResponse {
	switch req.Method {
	case "initialize":
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"protocolVersion": ProtocolVersion,
				"capabilities": map[string]any{
					"tools": map[string]any{"listChanged": false},
				},
				"serverInfo": map[string]any{
					"name":    ServerName,
					"version": ServerVersion,
				},
				"instructions": "Use search_skills and get_skill to discover and load official Agent Skills " +
					"from the connected marketplaces before answering domain-specific tasks.",
			},
		}

	case "ping":
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  map[string]any{},
		}

	case "tools/list":
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"tools": toolDefinitions(),
			},
		}

	case "tools/call":
		var params toolCallParams
		if err := json.Unmarshal(req.Params, &params); err != nil {
			return rpcResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Error:   &rpcError{Code: -32602, Message: "invalid tools/call params"},
			}
		}

		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  h.callTool(params.Name, params.Arguments),
		}

	default:
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &rpcError{Code: -32601, Message: fmt.Sprintf("method %q not found", req.Method)},
		}
	}
}

func toolDefinitions() []toolDefinition {
	readOnly := map[string]any{
		"readOnlyHint":    true,
		"destructiveHint": false,
		"idempotentHint":  true,
		"openWorldHint":   false,
	}

	return []toolDefinition{
		{
			Name: "search_skills",
			Description: "Search live public and internal Agent Skill marketplaces (engineering, frameworks, " +
				"DevOps/CI, security, QA, documentation, and organization workflows). " +
				"Call this first on domain-specific requests, then load the matching skill with get_skill.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query": map[string]any{
						"type":        "string",
						"description": "Keywords describing the task or technology (e.g. 'typo3 upgrade', 'jira', 'security audit').",
					},
					"source": map[string]any{
						"type":        "string",
						"description": "Optional marketplace ID filter (e.g. 'public' or 'internal').",
					},
					"limit": map[string]any{
						"type":        "integer",
						"description": "Maximum number of matching skills to return (default 15, max 50).",
					},
				},
				"required": []string{"query"},
			},
			Annotations: readOnly,
		},
		{
			Name:        "list_skills",
			Description: "List all available Agent Skills across the connected marketplaces, optionally filtered by marketplace source or category.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"source": map[string]any{
						"type":        "string",
						"description": "Optional marketplace ID filter (e.g. 'public' or 'internal').",
					},
					"category": map[string]any{
						"type":        "string",
						"description": "Optional category filter (e.g. 'development', 'security', 'devops', 'workflow').",
					},
				},
			},
			Annotations: readOnly,
		},
		{
			Name:        "get_skill",
			Description: "Fetch the full SKILL.md instructions and the list of available supporting files for a specific skill by its ID or name.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"skill_id": map[string]any{
						"type":        "string",
						"description": "Skill ID returned by search_skills/list_skills or exact skill name.",
					},
				},
				"required": []string{"skill_id"},
			},
			Annotations: readOnly,
		},
		{
			Name:        "get_skill_file",
			Description: "Read a specific supporting file (such as references/* or scripts/*) belonging to a skill.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"skill_id": map[string]any{
						"type":        "string",
						"description": "Skill ID or name.",
					},
					"path": map[string]any{
						"type":        "string",
						"description": "Relative file path from the skill's file list.",
					},
				},
				"required": []string{"skill_id", "path"},
			},
			Annotations: readOnly,
		},
	}
}

func (h *Handler) callTool(name string, rawArgs json.RawMessage) toolResult {
	switch name {
	case "search_skills":
		return h.toolSearchSkills(rawArgs)
	case "list_skills":
		return h.toolListSkills(rawArgs)
	case "get_skill":
		return h.toolGetSkill(rawArgs)
	case "get_skill_file":
		return h.toolGetSkillFile(rawArgs)
	default:
		return errResult(fmt.Sprintf("unknown tool %q", name))
	}
}

func (h *Handler) toolSearchSkills(rawArgs json.RawMessage) toolResult {
	var args struct {
		Query  string `json:"query"`
		Source string `json:"source"`
		Limit  int    `json:"limit"`
	}

	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return errResult("invalid arguments for search_skills")
	}

	hits := h.store.Search(args.Query, args.Source, args.Limit)
	stats := h.store.Stats()

	return jsonTextResult(map[string]any{
		"query":        args.Query,
		"count":        len(hits),
		"last_sync_at": stats.LastSyncAt,
		"skills":       hits,
	})
}

func (h *Handler) toolListSkills(rawArgs json.RawMessage) toolResult {
	var args struct {
		Source   string `json:"source"`
		Category string `json:"category"`
	}

	if len(rawArgs) > 0 && string(rawArgs) != "null" {
		if err := json.Unmarshal(rawArgs, &args); err != nil {
			return errResult("invalid arguments for list_skills")
		}
	}

	items := h.store.List(args.Source, args.Category)
	stats := h.store.Stats()

	return jsonTextResult(map[string]any{
		"count":        len(items),
		"last_sync_at": stats.LastSyncAt,
		"skills":       items,
	})
}

func (h *Handler) toolGetSkill(rawArgs json.RawMessage) toolResult {
	var args struct {
		SkillID string `json:"skill_id"`
	}

	if err := json.Unmarshal(rawArgs, &args); err != nil || strings.TrimSpace(args.SkillID) == "" {
		return errResult("missing required parameter 'skill_id'")
	}

	sk, ok := h.store.Get(args.SkillID)
	if !ok {
		return errResult(fmt.Sprintf("skill %q not found; call search_skills or list_skills first", args.SkillID))
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "# Skill: %s (%s)\n", sk.Name, sk.ID)
	fmt.Fprintf(&sb, "- Source: %s | Category: %s | Package: %s\n", sk.Source, sk.Category, sk.Package)

	if sk.RepoURL != "" {
		fmt.Fprintf(&sb, "- Repository: %s\n", sk.RepoURL)
	}

	if len(sk.FileList) > 0 {
		fmt.Fprintf(&sb, "- Supporting files (load via get_skill_file): %s\n", strings.Join(sk.FileList, ", "))
	}

	sb.WriteString("\n---\n\n")
	sb.WriteString(sk.SkillMD)

	return toolResult{
		Content: []toolContent{{Type: "text", Text: sb.String()}},
	}
}

func (h *Handler) toolGetSkillFile(rawArgs json.RawMessage) toolResult {
	var args struct {
		SkillID string `json:"skill_id"`
		Path    string `json:"path"`
	}

	if err := json.Unmarshal(rawArgs, &args); err != nil ||
		strings.TrimSpace(args.SkillID) == "" ||
		strings.TrimSpace(args.Path) == "" {
		return errResult("missing required parameters 'skill_id' and 'path'")
	}

	content, ok := h.store.GetFile(args.SkillID, args.Path)
	if !ok {
		return errResult(fmt.Sprintf("file %q not found in skill %q", args.Path, args.SkillID))
	}

	return toolResult{
		Content: []toolContent{{Type: "text", Text: content}},
	}
}

func jsonTextResult(v any) toolResult {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return errResult("failed to marshal response")
	}

	return toolResult{
		Content: []toolContent{{Type: "text", Text: string(b)}},
	}
}

func errResult(msg string) toolResult {
	return toolResult{
		Content: []toolContent{{Type: "text", Text: msg}},
		IsError: true,
	}
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

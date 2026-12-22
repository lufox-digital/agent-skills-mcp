# AGENTS.md

## Project Overview

`agent-skills-mcp` is a zero-dependency Go (`go 1.27`) StreamableHTTP MCP server that indexes one or more GitHub and GitLab [Agent Skills](https://agentskills.io/) marketplaces and exposes them as read-only MCP tools for Gemini Enterprise (`enterprise.gemini.google.com`) and other MCP clients.

## Architecture & Package Layout

| Path | Responsibility |
| :--- | :--- |
| `cmd/agent-skills-mcp/main.go` | HTTP server wiring (`/mcp`, `/healthz`, `/.well-known/oauth-protected-resource`, `/webhooks/github`, `/webhooks/gitlab`), signal handling, graceful shutdown |
| `internal/config/` | Environment configuration parsing, marketplace definitions, strict startup validation |
| `internal/store/` | Lock-free atomic snapshot (`atomic.Pointer`), weighted token search, priority override resolution, path traversal guard |
| `internal/sync/` | Concurrent HTTPS tarball fetcher (no `git` binary, host allowlist against SSRF, tar-bomb limits), `marketplace.json` resolver, YAML frontmatter parser |
| `internal/auth/` | OAuth 2.0 Bearer validation against an OIDC UserInfo endpoint, verified-email & domain allowlist, SHA-256 TTL token cache, protected resource metadata (RFC 9728) for client sign-in |
| `internal/mcp/` | Stateless MCP StreamableHTTP (`2025-03-26`) JSON-RPC 2.0 handler exposing `search_skills`, `list_skills`, `get_skill`, `get_skill_file` |

## Engineering Rules

- **Zero third-party Go dependencies:** Keep `go.mod` free of external `require` entries so the supply-chain surface remains minimal.
- **No shell execution or `git` subprocesses:** All repository synchronization must use HTTPS archive downloads with host allowlisting and size caps.
- **Linting & Verification:** Code must pass `go test -race ./...`, `go vet ./...`, and `.golangci.yml` (`golangci-lint` v2).
- **No internal/private defaults in source code:** Never commit internal hostnames, private repository paths, or credentials.

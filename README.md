# Agent Skills MCP Server

A zero-dependency Go (**Go 1.27**) **StreamableHTTP MCP server** that continuously syncs one or more GitHub and GitLab [Agent Skills](https://agentskills.io/) marketplaces and serves them live to **Gemini Enterprise** (`enterprise.gemini.google.com`) and any MCP-compatible client.

Designed for organizations whose skill catalogs update daily and who want to distribute both public and private skills to every employee through a single admin-managed connector in `gemini.admin.google.com` — without manually re-uploading ZIP archives.

## Why This Architecture?

* **Zero Third-Party Dependencies:** Built exclusively on the Go 1.27 standard library (`0` external Go modules) — minimal supply-chain attack surface.
* **No `git` Binary, No Shell Exec:** Fetches repositories as HTTPS `.tar.gz` archives with strict host allowlisting (SSRF defense), archive/file size limits (tar-bomb defense), symlink ignoring, and path-traversal protection.
* **Lock-Free Reads:** Uses an immutable snapshot swapped via `atomic.Pointer` — MCP clients never block during background syncs.
* **Stable Generic Tool Surface:** Exposes 4 read-only tools (`search_skills`, `list_skills`, `get_skill`, `get_skill_file`), so adding or editing skills in Git never requires clicking *Refresh tools* in `gemini.admin.google.com`.
* **Multi-Marketplace Priority:** Supports combining public and private marketplaces (GitHub + GitLab); higher-priority marketplaces (e.g. `internal`) automatically take precedence when both define the same skill name.
* **Hardened Runtime:** Multi-stage build into `gcr.io/distroless/static-debian13:nonroot`, read-only root filesystem, `cap_drop: ALL`, and OAuth 2.0 Bearer verification via OIDC UserInfo.

## Supported Marketplace Formats

Each configured repository may contain:
* `.claude-plugin/marketplace.json` (preferred — includes rich descriptions)
* `.agents/plugins/marketplace.json`
* Direct `SKILL.md` directories (monorepo without a `marketplace.json`)

Plugin sources inside `marketplace.json` can be:
* Relative paths (`"./plugins/my-skill"`)
* GitHub references (`{"source": "github", "repo": "org/skill-repo"}`)
* Git URLs (`{"source": "url", "url": "https://git.example.com/group/skill-repo.git"}`), also in SSH form (`git@git.example.com:group/skill-repo.git`); the download always uses HTTPS

Multi-skill repositories (multiple `SKILL.md` files per repository) are discovered recursively.

Each marketplace uses only its own token, and only on its own host. Plugin repositories on any other host are downloaded without a token, so they must be public. An entry in `MARKETPLACES_JSON` without a `token` uses `GITHUB_TOKEN` or `GITLAB_TOKEN`; `GITLAB_TOKEN` can serve only one GitLab host.

When a download fails temporarily, the affected skills stay available in their last fetched version, and `/healthz` reports the number of failures as `sync_errors`. A repository that answers HTTP 404 or 410 is removed from the index. If a sync would leave the index empty, the previous index stays in place.

## Exposed MCP Tools (Read-Only)

| Tool | Description |
| :--- | :--- |
| `search_skills` | Weighted search across skill ID, name, package, category, description, and `SKILL.md` content |
| `list_skills` | List available skills, optionally filtered by `source` (marketplace ID) or `category` |
| `get_skill` | Retrieve full `SKILL.md` instructions plus the list of available supporting files (`references/`, `scripts/`, etc.) |
| `get_skill_file` | Retrieve a specific supporting file from a skill on demand |

## Quickstart (Docker Compose)

```bash
cp .env.example .env
# Configure your marketplaces, tokens, OAuth UserInfo URL, and allowed email domains in .env
docker compose up -d --build
```

Verify the health endpoint:

```bash
curl -s http://127.0.0.1:8080/healthz
```

The image contains a health check that queries the same endpoint with `/agent-skills-mcp healthcheck`. Docker reports the container as `starting` until the first sync is complete. If the first sync takes longer than the start period of 600 seconds, Docker reports `unhealthy` after three more failed checks, and `healthy` as soon as a check succeeds.

Expose the service over **HTTPS (port 443)** via your reverse proxy (Caddy, Traefik, Nginx, or Cloud Run):
* `POST https://skills-mcp.example.com/mcp` — StreamableHTTP MCP endpoint
* `GET https://skills-mcp.example.com/.well-known/oauth-protected-resource/mcp` — Sign-in metadata for Claude and ChatGPT (when `MCP_PUBLIC_URL` is set)
* `POST https://skills-mcp.example.com/webhooks/github` — Optional GitHub push webhook (`X-Hub-Signature-256`)
* `POST https://skills-mcp.example.com/webhooks/gitlab` — Optional GitLab push webhook (`X-Gitlab-Token`)

CI publishes the `main` branch as `ghcr.io/lufox-digital/agent-skills-mcp:main`.

### Sharing one host with other MCP servers

The service can sit below a path of a shared host, for example `https://mcp.example.com/skills`. Set `MCP_PUBLIC_URL` to that address and let the reverse proxy map these paths:

| Public path | Path in the container |
| :--- | :--- |
| `/skills` | `/mcp` |
| `/.well-known/oauth-protected-resource/skills` | unchanged |
| `/skills/webhooks/github` | `/webhooks/github` |
| `/skills/webhooks/gitlab` | `/webhooks/gitlab` |

Do not route `/.well-known/oauth-protected-resource` without a suffix on a shared host: that address belongs to no single server.

## Connecting to Gemini Enterprise (`gemini.admin.google.com`)

### 1. Create an OAuth 2.0 Client (Google Workspace OIDC or GitLab OIDC)

For **Google Workspace OIDC** (recommended when your users sign in with Google Workspace):
1. In Google Cloud Console, go to **Google Auth Platform → Clients → Create client** (**Web application**).
2. Under **Google Auth Platform → Audience**, set the user type to **Internal**.
3. Add the Authorized redirect URI:
   ```text
   https://vertexaisearch.cloud.google.com/oauth-redirect
   ```
4. Set in `.env`:
   ```env
   AUTH_MODE=oidc
   OAUTH_USERINFO_URL=https://openidconnect.googleapis.com/v1/userinfo
   ALLOWED_EMAIL_DOMAINS=your-company.com
   ```

*(Alternatively, for GitLab OIDC, register an application with scopes `openid email` and redirect URI `https://vertexaisearch.cloud.google.com/oauth-redirect`, then point `OAUTH_USERINFO_URL` to `https://git.example.com/oauth/userinfo`.)*

### 2. Add the Custom MCP Server in Gemini Admin Console

1. Sign in at `https://gemini.admin.google.com` as an administrator.
2. Go to **Library → Connectors → Add MCP Server**:
   * **Name:** `Agent Skills`
   * **Server URL:** `https://skills-mcp.example.com/mcp` *(StreamableHTTP)*
   * **Authentication:** `OAuth 2.0`
     * **Authorization URL:** `https://accounts.google.com/o/oauth2/v2/auth` *(or `https://git.example.com/oauth/authorize`)*
     * **Token URL:** `https://oauth2.googleapis.com/token` *(or `https://git.example.com/oauth/token`)*
     * **Scopes:** `openid email`
     * **Authorization URL Parameters** (Google only): `&access_type=offline&prompt=consent`, so that Gemini can renew the sign-in when the access token expires after one hour
     * **Client ID / Client Secret:** from Step 1
3. Click **Verify**, save the connector, and set all four read-only tools to **Allow**.

### 3. Optional: Static Router Skill

Upload `examples/skills-router-SKILL.md` once under **Customize → Skills → Upload skill** in `https://enterprise.gemini.google.com/` and share it with your organization so Gemini reliably checks your MCP server before domain-specific tasks.

## Connecting to Claude and ChatGPT

Both clients read the authorization server from the server's [protected resource metadata](https://www.rfc-editor.org/rfc/rfc9728). The clients connect from the internet, so `/mcp` and `/.well-known/oauth-protected-resource` must be publicly reachable through the reverse proxy.

1. Set the address of the MCP endpoint exactly as users enter it:
   ```env
   MCP_PUBLIC_URL=https://skills-mcp.example.com/mcp
   # Only for providers other than Google, together with OAUTH_USERINFO_URL:
   # OAUTH_ISSUER_URL=https://git.example.com
   ```
2. Create an OAuth client with the scopes `openid email`, as described for Gemini Enterprise. Add these redirect URIs:
   * **Claude:** `https://claude.ai/api/mcp/auth_callback`
   * **ChatGPT:** the redirect URI that ChatGPT shows on the management page of the MCP server
3. Add the server URL as a custom connector and enter the client ID and secret. Do not choose automatic registration: Google does not offer it, and GitLab grants automatically registered clients only the `mcp` scope, which does not include the email address.
4. Sign in with one account and call `list_skills` before you roll the connector out. Call it again after more than one hour: Google access tokens expire after one hour, and the client then needs a refresh token.

With Google as the authorization server, the server asks clients for the scope `offline_access` in addition to `openid email`, because Google issues a refresh token only on request. Google returns the refresh token only on the first consent. If a client asks for a new sign-in every hour, remove its access under [Google Account connections](https://myaccount.google.com/connections) and connect again.

## Configuration Reference

| Variable | Default | Description |
| :--- | :--- | :--- |
| `LISTEN_ADDR` | `:8080` | HTTP listen address |
| `MARKETPLACES_JSON` | *(empty)* | Optional JSON array of marketplace definitions (overrides `PUBLIC_*`/`INTERNAL_*`) |
| `PUBLIC_MARKETPLACE_REPO` | *(empty)* | GitHub `owner/repo` for the `public` marketplace |
| `PUBLIC_MARKETPLACE_REF` | `main` | Branch or tag for the `public` marketplace |
| `GITHUB_TOKEN` | *(empty)* | Read-only GitHub PAT, required for private repositories; without it, public archives are downloaded from `github.com` outside the API |
| `INTERNAL_GITLAB_HOST` | *(empty)* | GitLab hostname (e.g. `git.example.com`) |
| `INTERNAL_MARKETPLACE_REPO` | *(empty)* | GitLab `group/project` for the `internal` marketplace |
| `INTERNAL_MARKETPLACE_REF` | `main` | Branch or tag for the `internal` marketplace |
| `GITLAB_TOKEN` | *(empty)* | Read-only GitLab token (`read_api` scope) |
| `GITLAB_SKIP_PRIVATE` | `false` | `true` leaves out plugin repositories that are private GitLab projects or limit their repository to members. Every signed-in user can read every indexed skill, so set it when `GITLAB_TOKEN` can read projects that not everyone may see. The marketplace repository itself is not checked |
| `SYNC_INTERVAL` | `15m` | Periodic fallback sync interval |
| `SYNC_CONCURRENCY` | `8` | Max parallel repository tarball fetches (1–32) |
| `HTTP_TIMEOUT` | `20s` | Timeout for each archive download and UserInfo request |
| `MAX_ARCHIVE_MB` | `25` | Max compressed archive size in MiB (1–200) |
| `MAX_FILE_KB` | `512` | Larger files in an archive are skipped, in KiB (16–4096) |
| `LOG_LEVEL` | `info` | `debug`, `info`, `warn` or `error` |
| `AUTH_MODE` | `oidc` | `oidc` (required in production) or `disabled` (local dev only) |
| `OAUTH_USERINFO_URL` | `https://openidconnect.googleapis.com/v1/userinfo` | HTTPS OIDC UserInfo endpoint for Bearer verification |
| `MCP_PUBLIC_URL` | *(empty)* | Public HTTPS URL of the MCP endpoint exactly as clients enter it, including its path (`/mcp`, or the path the reverse proxy maps to it). Enables the sign-in metadata for Claude and ChatGPT |
| `OAUTH_ISSUER_URL` | `https://accounts.google.com` with the default `OAUTH_USERINFO_URL` | Issuer URL of the authorization server, exactly as its own metadata states it. Required for other providers when `MCP_PUBLIC_URL` is set |
| `ALLOWED_EMAIL_DOMAINS` | *(required in `oidc` mode)* | Comma-separated allowlist of verified email domains |
| `TOKEN_CACHE_TTL` | `5m` | TTL for hashed (`SHA-256`) valid token cache entries |
| `ALLOWED_ORIGINS` | *(empty)* | Comma-separated browser origins accepted at `/mcp` (e.g. `https://app.example.com`); a request with any other `Origin` header gets HTTP 403. `https://claude.ai`, `https://claude.com` and `https://chatgpt.com` are accepted as well when `MCP_PUBLIC_URL` is set. The server sends no CORS headers; add them in the reverse proxy for cross-origin browser clients |
| `GITHUB_WEBHOOK_SECRET` | *(empty)* | HMAC-SHA256 secret for `/webhooks/github` |
| `GITLAB_WEBHOOK_TOKEN` | *(empty)* | Secret token for `/webhooks/gitlab` |

## Development

```bash
go test -race ./...
go vet ./...
golangci-lint run
```

## License

MIT — Copyright (c) 2026 Lufox Digital GmbH. See [LICENSE](LICENSE).

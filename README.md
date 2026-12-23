# jmap-mcp

A lightweight, folder-scoped, strictly read-only **Model Context Protocol (MCP)** server written in Go (zero third-party dependencies) that talks directly to **JMAP (RFC 8620 / RFC 8621)** servers such as Fastmail.

Standard JMAP API tokens and Fastmail's hosted MCP cannot restrict access to individual email folders—they only scope by data capability. `jmap-mcp` enforces an explicit, fail-closed folder allowlist in front of JMAP so AI agents can read mail only from folders you deliberately expose.

## Features

- **Strict folder-path allowlist:** Exact folder path matching (`Agent,Work/Receipts`) with no wildcards and no implicit subfolder exposure.
- **Fail-closed by design:**
  - Startup eagerly validates the JMAP session and verifies every configured folder exists (fails fast on invalid credentials or typos).
  - Lazy TTL mailbox cache (default `60s`, no background polling) coalesced under a mutex; fails closed immediately if refresh fails or a configured folder is deleted/renamed.
  - Structured JMAP `FilterOperator` search queries (`AND(OR(inMailbox: allowed_1, ...), userFilter)`) prevent filter injection, paired with post-fetch `mailboxIds` verification.
  - Cross-folder threads automatically strip disallowed messages and hide disallowed folder names.
  - Attachment downloads require both `email_id` and `blob_id` and verify both email folder membership and blob ownership before fetching.
- **Read-only by default, opt-in archive-only:** By default exposes only 5 read-only tools (`list_folders`, `search_email`, `read_email`, `read_thread`, `read_attachment`) and enforces a read-only JMAP method allowlist at the transport client layer. Optionally, `JMAP_ALLOW_ARCHIVE=true` enables a 6th narrowly scoped `archive_email` tool that moves allowlisted emails to the server-configured Archive folder without exposing delete, arbitrary move, or flag/keyword mutations.
- **Dual transports:** Supports **Streamable HTTP** (with optional bearer auth and `/healthz`) and **stdio** in a single static binary.
- **Minimal container image:** `CGO_ENABLED=0` multi-arch (`linux/amd64`, `linux/arm64`) `FROM scratch` image running as non-root (`65532:65532`) with a built-in `--healthcheck` command.

## Security Recommendations

For defense-in-depth with Fastmail (or another JMAP provider):

1. **Mint the narrowest Mail JMAP API token:**
   - **Read-only mode (default):** In Fastmail Settings → Privacy & Security → Integrations → API tokens, create a token with **Read-only** Mail access (`urn:ietf:params:jmap:mail`) only.
   - **With archival enabled (`JMAP_ALLOW_ARCHIVE=true`):** JMAP tokens do not offer an archive-only scope, so `Email/set` requires a **Read-Write** Mail token (`urn:ietf:params:jmap:mail`, still **without** `urn:ietf:params:jmap:submission` so the token cannot send mail). `jmap-mcp` enforces archive-only transitions at the MCP and transport layers (never sending `create`, `destroy`, or `keywords` updates, and rejecting `trash`/`junk` destinations), and fails fast at startup if a read-only token is provided while archival is enabled.
2. **Isolate credentials:** Run `jmap-mcp` in its own container so upstream MCP hubs or agent sandboxes never hold your JMAP API token.
3. **Protect Streamable HTTP:** Set `MCP_AUTH_TOKEN` and bind the container to an internal-only Docker network or loopback interface.
4. **Harden the container:** Run with `read_only: true`, `cap_drop: [ALL]`, `security_opt: [no-new-privileges:true]`, and a pinned image tag or digest.

## Quick Start

### Docker (Streamable HTTP)

```bash
docker run --rm \
  --read-only \
  --cap-drop=ALL \
  --security-opt=no-new-privileges:true \
  -p 127.0.0.1:8080:8080 \
  -e JMAP_API_TOKEN="fmu1-..." \
  -e JMAP_ALLOWED_FOLDERS="Agent,Work/Receipts" \
  -e MCP_AUTH_TOKEN="your-mcp-bearer-token" \
  ghcr.io/stevwonder/jmap-mcp:latest
```

The Streamable HTTP endpoint is served at `http://127.0.0.1:8080/mcp` and health checks at `http://127.0.0.1:8080/healthz`.

### Docker Compose (Hardened Example)

```yaml
services:
  jmap-mcp:
    image: ghcr.io/stevwonder/jmap-mcp:v0.1.0
    read_only: true
    cap_drop:
      - ALL
    security_opt:
      - no-new-privileges:true
    environment:
      JMAP_API_TOKEN: ${JMAP_API_TOKEN}
      JMAP_ALLOWED_FOLDERS: "Agent,Work/Receipts"
      JMAP_CACHE_TTL: "60s"
      MCP_AUTH_TOKEN: ${MCP_AUTH_TOKEN}
    networks:
      - mcp-internal
```

### Local Binary (stdio)

```bash
go build -o jmap-mcp ./cmd/jmap-mcp

JMAP_API_TOKEN="fmu1-..." \
JMAP_ALLOWED_FOLDERS="Agent,Work/Receipts" \
./jmap-mcp --transport=stdio
```

## Configuration

All settings can be configured via environment variables; most also accept CLI flags (flags override environment variables).

| Environment Variable | CLI Flag | Default | Description |
| --- | --- | --- | --- |
| `JMAP_API_TOKEN` | — | *(required)* | JMAP Bearer API token. Falls back to `FASTMAIL_API_TOKEN` if unset. |
| `FASTMAIL_API_TOKEN` | — | — | Fallback alias for `JMAP_API_TOKEN`. |
| `JMAP_ALLOWED_FOLDERS` | `--allowed-folders` | *(required)* | Comma-separated exact folder paths (e.g. `Agent,Work/Receipts`). Wildcards and empty segments are rejected; nested subfolders are not exposed implicitly. |
| `JMAP_ALLOW_ARCHIVE` | `--allow-archive` | `false` | Opt-in flag to register the `archive_email` tool. Requires a read-write Mail JMAP token. Does not expose the archive folder for reading unless also listed in `JMAP_ALLOWED_FOLDERS`. |
| `JMAP_ARCHIVE_FOLDER` | `--archive-folder` | *(JMAP role `archive`)* | Optional exact folder path for the archive destination (requires `JMAP_ALLOW_ARCHIVE=true`). Rejects folders with JMAP role `trash` or `junk`. |
| `JMAP_SESSION_URL` | `--jmap-session-url` | `https://api.fastmail.com/jmap/session` | JMAP Session discovery URL (works with Fastmail and any RFC 8620/8621 server). |
| `JMAP_ACCOUNT_ID` | `--jmap-account-id` | *(primary mail account)* | Optional JMAP account ID override. |
| `JMAP_CACHE_TTL` | `--cache-ttl` | `60s` | Lazy refresh TTL for `Mailbox/get` folder ID resolution. |
| `JMAP_HTTP_TIMEOUT` | `--http-timeout` | `30s` | Timeout for upstream JMAP HTTP requests. |
| `JMAP_MAX_ATTACHMENT_BYTES` | `--max-attachment-bytes` | `5242880` (5 MiB) | Maximum attachment download size in bytes. |
| `MCP_TRANSPORT` | `--transport` | `http` | Transport mode: `http` (Streamable HTTP) or `stdio`. |
| `MCP_LISTEN_ADDR` | `--listen` | `:8080` | Listen address when `MCP_TRANSPORT=http`. |
| `MCP_ENDPOINT_PATH` | `--endpoint` | `/mcp` | HTTP path for the Streamable HTTP endpoint. |
| `MCP_AUTH_TOKEN` | — | *(disabled)* | Optional bearer token required in `Authorization: Bearer <token>` on the MCP HTTP endpoint (`/healthz` remains unauthenticated). |
| `LOG_LEVEL` | `--log-level` | `info` | Log level (`debug`, `info`, `warn`, `error`). Logs always go to `stderr`. |

## MCP Tools

The 5 default tools are strictly read-only (`readOnlyHint: true`, `destructiveHint: false`); all tools reject unknown/injected arguments.

| Tool | Parameters | Description |
| --- | --- | --- |
| `list_folders` | *(none)* | Returns allowlisted folders with exact `path`, `id`, `name`, `role`, and message/unread counts. |
| `search_email` | `folder`, `query`, `from`, `to`, `cc`, `subject`, `body`, `has_attachment`, `unread`, `before`, `after`, `limit`, `offset` | Searches emails strictly within allowed folders using a structured `AND(OR(inMailbox...), userFilter)` query plus post-fetch verification. |
| `read_email` | `email_id` *(required)*, `include_html`, `max_body_chars` | Reads headers, body, and attachment metadata for a single email after verifying its `mailboxIds` overlap the allowlist. |
| `read_thread` | `thread_id` *(required)*, `include_html`, `max_body_chars` | Reads a thread chronologically while stripping any messages not in an allowed folder. |
| `read_attachment` | `email_id` *(required)*, `blob_id` *(required)* | Verifies `email_id` is in an allowed folder and owns `blob_id` as an attachment before downloading (UTF-8 for text MIME types, base64 otherwise). |
| `archive_email` *(opt-in)* | `email_id` *(required)* | Registered only when `JMAP_ALLOW_ARCHIVE=true` (`readOnlyHint: false`, `destructiveHint: false`, `idempotentHint: true`). Verifies `email_id` is in an allowed folder, then removes it from its allowed folder(s) and adds it to the resolved Archive folder without touching non-allowlisted folders, keywords/flags, or deleting mail. |

## Development

```bash
# Run unit & security bypass tests with the race detector
go test -v -race ./...

# Static analysis
go vet ./...

# Build static binary
CGO_ENABLED=0 go build -trimpath -o jmap-mcp ./cmd/jmap-mcp
```

## License

Licensed under the [GNU Affero General Public License v3.0](LICENSE).
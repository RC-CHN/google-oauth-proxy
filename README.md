# Google OAuth Proxy

A standalone Go proxy that exposes the official OpenAI Chat Completions API (`/v1/chat/completions`, `/v1/models`) on top of Google's Interactions per-user-quota endpoint (`v1beta/interactions:createPerUserQuota`) using Google OAuth 2.0 with PKCE, OIDC, and RFC 9449 DPoP.

The WebUI is a React + Mantine single-page app embedded into the Go binary with `go:embed`. One binary serves the dashboard, the management API, and the OpenAI-compatible API.

## Features

- Google OAuth 2.0 Desktop App sign-in with PKCE S256, per-sign-in P-256 DPoP device keys, and ES256 raw `R||S` proofs.
- Refresh handling for both `400 use_dpop_nonce` and `400 invalid_dpop_proof` clock-skew retries, with serialized/coalesced token refreshes.
- Loopback callback listener on `127.0.0.1:<port>/oauth2callback` plus manual callback URL paste for remote hosts.
- Credentials persisted to `credentials.json` with atomic `0600` writes; symlinked data directories and credential files are rejected.
- OpenAI-compatible `/v1/chat/completions`: streaming and non-streaming, multi-turn history, images (data URLs and remote fetch), function calling with `$ref` schema resolution, `reasoning_content`, `tool_calls[].extra_content.google.thought_signature`, `tool_choice`, `reasoning_effort` / `thinking_level`, `usage` (including `stream_options.include_usage`).
- `/v1/models` returns the configured static model catalog, because per-user-quota OAuth tokens cannot call `models.list`.
- Optional API access key (`api_key`) protecting `/v1/*` and `/api/*` with `Authorization: Bearer <key>` or `X-Api-Key`.
- Embedded React WebUI: sign-in flow, token inspection, manual refresh, inference test, settings editor, and a streaming chat playground.
- Build-time injected defaults: CI and container builds pass `DEFAULT_CLIENT_ID`, `DEFAULT_CLIENT_SECRET`, `DEFAULT_USER_AGENT`, and `DEFAULT_ACCEPT` through ldflags/build args; source builds start with empty defaults, and everything stays editable at runtime in the dashboard or `config.json`.

## Build

Requirements: Go 1.24+, Node.js, pnpm.

```bash
make build
```

`make build` builds the WebUI (`web/dist`) and compiles `bin/google-oauth-proxy` with the embedded assets. To rebuild only one side:

```bash
make web        # pnpm install + vite build
go build -o bin/google-oauth-proxy ./cmd/google-oauth-proxy
```

`web/dist` is generated and not tracked. Run `make web` once before invoking `go build` or `go test` directly; `make build`, `make test`, and `make lint` build it automatically.

The repository-root `VERSION` file is the single source of truth for the release version. `make build` reads it to inject `v$(cat VERSION)` into the Go binary via `-ldflags -X main.version=...`, and `web/vite.config.ts` reads it to define `__APP_VERSION__` for the WebUI at build time. Release tags must match `v$(cat VERSION)`.

Default OAuth client credentials and headers are injected at build time, never committed to the repository. The Makefile, Docker build, and release workflow read `DEFAULT_CLIENT_ID`, `DEFAULT_CLIENT_SECRET`, `DEFAULT_USER_AGENT`, and `DEFAULT_ACCEPT`:

```bash
make build DEFAULT_CLIENT_ID=... DEFAULT_CLIENT_SECRET=... \
  DEFAULT_USER_AGENT=my-app/1.0 DEFAULT_ACCEPT=text/event-stream
```

## Run

```bash
./bin/google-oauth-proxy
```

Defaults: listens on `127.0.0.1:8080`, stores configuration and credentials under the OS user config directory (`~/.config/google-oauth-proxy` on Linux).

Flags and environment variables:

| Flag | Environment | Default | Description |
| --- | --- | --- | --- |
| `-listen` | `GOOGLE_OAUTH_PROXY_LISTEN` | `127.0.0.1:8080` | HTTP listen address for WebUI, `/api/*`, and `/v1/*`. |
| `-data-dir` | `GOOGLE_OAUTH_PROXY_DATA_DIR` | user config dir | Directory for `config.json` and `credentials.json`. |
| `-web-dir` | — | embedded `web/dist` | Serve WebUI from a local directory instead (frontend development). |
| `-version` | — | — | Print the build version (`v<version>`) and exit. |

Open `http://127.0.0.1:8080/` for the dashboard.

## CI

- `.github/workflows/ci.yml` runs on pushes and pull requests: lints Go and the WebUI, runs `go test -race ./...`, builds the binary with the embedded WebUI, smoke tests it, uploads the linux/amd64 artifact, and builds/smoke tests the container image.
- `.github/workflows/release.yml` runs on `v*` tags (or manual dispatch): cross-compiles linux/darwin/windows binaries for amd64 and arm64 with the WebUI embedded, writes `SHA256SUMS`, publishes a GitHub release, and pushes multi-arch container images to GHCR (`ghcr.io/<owner>/<repo>:<version>`, `<major>.<minor>`, and `latest`).
- CI reads build-time defaults from the `DEFAULT_CLIENT_ID`, `DEFAULT_CLIENT_SECRET`, `DEFAULT_USER_AGENT`, and `DEFAULT_ACCEPT` repository secrets (falling back to repository variables); when unset, the builds use empty defaults.

## Releasing

Every release tag must point to a unique commit titled `chore: release vX.Y.Z` that sets `VERSION` (and `web/package.json`) to `X.Y.Z`. The release workflow refuses tags that do not match `VERSION`, that do not point to a commit with the release title, or that share a commit with another tag.

```bash
scripts/release.sh 0.2.0        # or: make release NEXT_VERSION=0.2.0
git push origin main
git push origin v0.2.0
```

## Docker

Build the image locally with `make docker` (or `docker build --build-arg VERSION=v$(cat VERSION) -t google-oauth-proxy .`). Pass `DEFAULT_CLIENT_ID`, `DEFAULT_CLIENT_SECRET`, `DEFAULT_USER_AGENT`, and `DEFAULT_ACCEPT` as build args to embed defaults. The image builds the WebUI and Go binary in separate stages, runs from `gcr.io/distroless/static-debian12:nonroot` as a non-root user, stores configuration and credentials under `/data`, and listens on `0.0.0.0:8080`.

```bash
docker run --rm -p 127.0.0.1:8080:8080 -v google-oauth-proxy-data:/data \
  ghcr.io/rc-chn/google-oauth-proxy:latest
```

The OAuth loopback callback listener binds `127.0.0.1` inside the container, so port mapping cannot reach it from the host. For container deployments, use the dashboard's manual callback URL paste, or run with `--network host` on Linux.

## Initial setup

1. Fresh data directories start with the build-injected OAuth client credentials and headers when the build provided them. To use your own app, create a Google OAuth Desktop App client in Google Cloud Console and replace `Client ID` / `Client Secret` on the dashboard **配置** page or via `GOOGLE_OAUTH_CLIENT_ID` / `GOOGLE_OAUTH_CLIENT_SECRET`.
2. Open the dashboard **配置** page to review the client credentials and scope.
3. On **概览与登录**, click **开始 Google 登录**, open the generated authorization URL, and complete sign-in. Local deployments receive the callback automatically on the loopback listener; otherwise paste the full `http://127.0.0.1:.../oauth2callback?...` URL from the browser address bar into the manual callback field.
4. Use **手动刷新 Token (DPoP)** and **测试推理** to verify the grant end-to-end.
5. Point an OpenAI client at `http://127.0.0.1:8080/v1` with model `gemini-4-hydrogen` (or any model from the configured list).

The requested scope must include `openid` and `https://www.googleapis.com/auth/generative-language.peruserquota`.

## Configuration

`config.json` lives in the data directory and is written with mode `0600`.

| Field | Default | Description |
| --- | --- | --- |
| `client_id` | build-injected (empty in source) | Google OAuth Desktop App Client ID seeded from the build-time default and editable at runtime (falls back to `GOOGLE_OAUTH_CLIENT_ID` when empty). |
| `client_secret` | build-injected (empty in source) | Google OAuth Client Secret seeded from the build-time default and editable at runtime (falls back to `GOOGLE_OAUTH_CLIENT_SECRET` when empty). |
| `scope` | `openid email profile https://www.googleapis.com/auth/generative-language.peruserquota` | OAuth scopes requested at sign-in. |
| `custom_headers` | build-injected defaults (empty in source) | Headers merged case-insensitively onto inference requests. Build-time defaults such as `User-Agent` and `Accept` are seeded when provided; an empty string removes a header. `Authorization` / `Content-Type` / `DPoP` / `x-goog-api-key` / `x-goog-user-project` are managed by the proxy and cannot be overridden. |
| `api_base` | `https://generativelanguage.googleapis.com/v1beta` | Must be the official HTTPS origin with path `/v1beta`, `/v1`, or `/v1alpha`. |
| `api_revision` | `""` | Optional `Api-Revision` request header; empty omits it. |
| `loopback_port` | `8787` | Preferred localhost OAuth callback port; `0` picks an ephemeral port. Falls back to another free port if busy. |
| `proxy` | `""` | Optional HTTP(S)/SOCKS5 proxy URL for token and inference requests. Empty inherits the process environment proxy. |
| `timeout` | `300` | SSE idle read timeout in seconds (1–86400). |
| `thinking_level` | `""` | Default `thinking_level` (`minimal`, `low`, `medium`, `high`, `xhigh`) when the request does not set `reasoning_effort`. |
| `models` | `gemini-4-hydrogen`, `gemini-4-neon`, `gemini-4-carbon`, `gemini-3.5-flash-lite`, `gemini-flash-lite-latest` | Static model catalog for `/v1/models`; the first entry is the default model. |
| `api_key` | `""` | Optional access key for `/v1/*` and `/api/*` (falls back to `GOOGLE_OAUTH_PROXY_API_KEY`). |

Browser-side changes from the WebUI apply immediately to the running process. When `api_key` is enabled, enter it in the dashboard header key dialog; the browser stores it in `localStorage` and sends it as a Bearer token.

Default credentials and headers are build-time injection points, not committed secrets. Release builds can embed a default OAuth client and header profile through ldflags/build args; everything remains editable at runtime from the dashboard, `/api/config`, or environment variables.

## OpenAI API

Base URL: `http://<listen>/v1`

Supported endpoints:

- `POST /v1/chat/completions`
- `GET /v1/models`

Example:

```bash
curl http://127.0.0.1:8080/v1/chat/completions \
  -H "Content-Type: application/json" \
  -d '{
    "model": "gemini-4-hydrogen",
    "messages": [{"role": "user", "content": "Hello"}],
    "stream": true
  }'
```

Supported request fields:

- `model`: `google/` prefix is stripped; empty uses the first configured model.
- `messages`: `system`/`developer`, `user` (string or content parts with `text` and `image_url` data URL / HTTP(S) URL), `assistant` (text, `reasoning_content` + `reasoning_signature`, AstrBot-style `{"type":"think","think":...,"encrypted":...}` parts, `tool_calls` with `extra_content.google.thought_signature`), `tool` (string or content parts).
- `tools`: function tools; local JSON Schema `$ref` pointers are resolved into a cleaned schema (`$defs`/`definitions`/`$schema` removed, boolean `additionalProperties` dropped, `required` sorted).
- `tool_choice`: `auto`, `required` (sent upstream as `any`), `none`, or a function object (`any`).
- `stream`, `stream_options.include_usage`, `temperature`, `top_p`, `top_k`, `seed`, `stop`, `max_tokens`, `max_completion_tokens`, `reasoning_effort`, `thinking_level`.

Responses follow OpenAI shapes: `chat.completion` / `chat.completion.chunk`, `reasoning_content`, tool call deltas with `extra_content.google.thought_signature`, `finish_reason` (`stop`, `tool_calls`, `length` for an `incomplete` upstream status), and `usage` mapped from `total_input_tokens`, `total_cached_tokens`, `total_output_tokens`, `total_thought_tokens`, `total_tool_use_tokens`.

Errors use the OpenAI error envelope (`{"error":{"message","type","param","code"}}`). Upstream 401 triggers one forced token refresh and replay; HTTP 5xx and transport failures retry once with backoff; 429/400/403 messages are formatted into actionable text (monthly allowance with reset time, per-minute burst limits, regional blocks, plan eligibility, scope/config errors).

## Web API

All responses are JSON; errors use the same `{"error": ...}` envelope.

- `GET /api/status`: OAuth readiness, account block (`sub`, `email`, `expires_at`, `expires_in`, `dpop_bound`, `has_dpop_nonce`, `scope`), pending attempt status, runtime config summary, model list.
- `GET /api/config` / `PUT /api/config`: read non-secret config and update settings. `client_secret` and `api_key` are write-only; omit them to keep current values, or use `clear_client_secret` / `clear_api_key`.
- `POST /api/login/start`: create a PKCE sign-in attempt and return `authorize_url`, `redirect_uri`, `loopback_listening`, `expires_in`.
- `POST /api/login/callback`: `{"callback_url": "..."}` completes the active attempt (scheme, host, port, path, and `state` are validated).
- `POST /api/login/cancel`: cancel the active attempt and close the loopback listener.
- `POST /api/refresh`: force a DPoP token refresh.
- `POST /api/test`: `{"model": "..."}` sends `Reply with OK.` and returns a preview; marks the credential as inference-tested.
- `POST /api/logout`: deletes local credentials and revokes the refresh token at `https://oauth2.googleapis.com/revoke`.

## Security notes

- Inference requests only go to `https://generativelanguage.googleapis.com`; redirects are disabled; forbidden headers are stripped and `Authorization: Bearer <token>` / `Content-Type: application/json` are enforced last.
- DPoP keys are generated per sign-in and persisted only inside `credentials.json` (`0600`). The exchange nonce is discarded; each refresh rotates the server `DPoP-Nonce`.
- The default listen address is loopback-only. If you bind a non-loopback address, set `api_key`.
- OAuth loopback callbacks are single-use and claimed atomically before the token exchange; attempts expire after 10 minutes.

## Development and testing

```bash
go test ./...          # unit and end-to-end tests with mock upstream
go test -race ./...
make lint              # gofmt, go vet, staticcheck (if installed), eslint, tsc --noEmit
cd web && pnpm dev     # Vite dev server proxying /api and /v1 to 127.0.0.1:8080
```

Test coverage mirrors the reference plugin scenarios in `references/astrbot_plugin_google_oauth/tests/test_google_oauth_plugin.py`: PKCE/DPoP/OIDC validation, loopback exchange with `use_dpop_nonce` and clock-skew refresh retries plus revoke, cancel-during-exchange and failed-delete handling, concurrent refresh coalescing and logout race, OpenCode-compatible inference headers and layered overrides, api_base validation, fragmented CRLF SSE parsing, `$ref` tool schema sanitization, non-stream/stream retry behavior, usage aggregation, deterministic payload serialization, error message formatting, and Web API/config/API-key boundaries.

## License

AGPL-3.0. See `LICENSE`.

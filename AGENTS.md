# AGENTS.md

Guidance for coding agents working in this repository.

## Project overview

`google-oauth-proxy` is a standalone Go proxy that exposes OpenAI-compatible `/v1/chat/completions` and `/v1/models` on top of Google's Interactions per-user-quota API (`v1beta/interactions:createPerUserQuota`), using Google OAuth 2.0 (PKCE + OIDC + RFC 9449 DPoP). A React + Mantine WebUI is embedded into the Go binary with `go:embed`. The deployment is single-user/single-admin and has no database.

Stack: Go 1.24 module using the standard library only (no external Go modules, no `go.sum`); React 19 + TypeScript 6.0.3 + Mantine 9 + Vite 8 built with pnpm 11 in `web/`.

## Layout

- `cmd/google-oauth-proxy/` — entrypoint, flags (`-listen`, `-data-dir`, `-web-dir`, `-version`), graceful shutdown.
- `internal/config/` — config defaults/normalization and `config.json` persistence.
- `internal/jsonx/` — shared JSON decoding helpers that preserve numbers with `UseNumber`.
- `internal/oauth/` — PKCE, P-256 DPoP proofs, OIDC ID token validation, loopback callback listener, token exchange/refresh, revoke, credential storage.
- `internal/interactions/` — Interactions API base validation, inference headers, SSE frame reader, stream state machine, tool schema `$ref` sanitization, error formatting.
- `internal/openai/` — OpenAI request/response types, message and tool conversion, streaming/non-streaming handlers, retries, media fetching.
- `internal/server/` — dashboard `/api/*` handlers, optional API-key middleware, SPA static serving from embedded `web/dist`.
- `web/` — Vite React app (`src/`) and `embed.go` embedding `web/dist`.
- `scripts/release.sh` — creates the required per-version release commit and tag.
- `references/` — untracked security-research material (including the reference AstrBot plugin and extracted `fx` binary); never commit it.

Dependency direction: `jsonx` and `config` are leaves; `oauth` uses `jsonx`; `interactions` uses `jsonx`; `openai` uses `config`, `jsonx`, `interactions`, `oauth`; `server` wires `config`, `oauth`, `openai`; `cmd` wires everything and passes the compiled version.

## Commands

`web/dist` is generated and ignored. `make build`, `make test`, `make test-race`, and `make lint` build it automatically; for direct `go build`/`go test`/`go vet`, run `make web` first (requires Node 24 and pnpm 11).

```bash
make web                     # pnpm install --frozen-lockfile && pnpm build
make build                   # build web/dist then bin/google-oauth-proxy with VERSION injected
make test                    # go test ./...
make test-race               # go test -race ./...
make lint                    # gofmt check, go vet, staticcheck (if installed), eslint, tsc --noEmit
make docker                  # build google-oauth-proxy image with VERSION build arg
make release NEXT_VERSION=0.2.0
cd web && pnpm dev           # Vite dev server proxying /api and /v1 to 127.0.0.1:8080
```

CI (`.github/workflows/ci.yml`) runs lint, `make test-race`, builds and smoke tests the binary, and builds and smoke tests the container image. Release (`.github/workflows/release.yml`) runs on `v*` tags, publishes cross-platform archives plus `SHA256SUMS`, and pushes multi-arch images to GHCR (`ghcr.io/<owner>/<repo>:<version>`, `<major>.<minor>`, `latest`).

## Versioning and releases

- `VERSION` at the repository root is the single source of truth for the version (`0.1.0`).
- `make build` reads `VERSION` and injects `v$(cat VERSION)` into the Go binary with `-trimpath -ldflags "-s -w -X main.version=..."`.
- `web/vite.config.ts` reads `../VERSION` and defines `__APP_VERSION__` for the WebUI at build time.
- `/api/status` returns the compiled `version`, and `-version` prints it.
- Every release tag `vX.Y.Z` must point to a unique commit titled `chore: release vX.Y.Z` that sets `VERSION` and `web/package.json` to `X.Y.Z`. Use `scripts/release.sh X.Y.Z` (or `make release NEXT_VERSION=X.Y.Z`) to create the commit and tag, then push `main` and the tag. The release workflow rejects tags whose `VERSION` differs, whose commit title differs, or that share a commit with another tag.

## Runtime and security invariants

- Config and credentials live in the data directory (`config.json`, `credentials.json`) with atomic `0600` writes; symlinked data directories and credential files are rejected.
- Optional `api_key` protects `/api/*` and `/v1/*` with `Authorization: Bearer <key>` or `X-Api-Key`.
- `api_base` must target `https://generativelanguage.googleapis.com` with path `/v1beta`, `/v1`, or `/v1alpha`; inference redirects are disabled; forbidden headers (`authorization`, `content-type`, `dpop`, `x-goog-api-key`, `x-goog-user-project`, hop-by-hop headers) are stripped and `Authorization` / `Content-Type` are enforced last.
- DPoP proofs are sent only to the token endpoint. Authorization code exchange is single-use and never retried; refresh retries once for `use_dpop_nonce` and once for `invalid_dpop_proof` using the server `Date` header for clock skew.
- Default client credentials and headers are build-time defaults, not source constants: `internal/config/config.go` exposes `DefaultClientID`, `DefaultClientSecret`, `DefaultUserAgent`, and `DefaultAccept`, injected with `-ldflags -X` from the `DEFAULT_CLIENT_ID`, `DEFAULT_CLIENT_SECRET`, `DEFAULT_USER_AGENT`, and `DEFAULT_ACCEPT` CI secrets/vars (empty in source builds). Runtime config and the WebUI override them.
- Never commit real OAuth client credentials or other secrets. Inject them through CI secrets or local build args (`make build DEFAULT_CLIENT_ID=...`).
- Container image: multi-stage build (Node -> Go -> `gcr.io/distroless/static-debian12:nonroot`), data under `/data`, listens on `0.0.0.0:8080`. The loopback OAuth callback cannot be reached through port mapping; use the dashboard's manual callback URL paste or `--network host`.

## Conventions and tests

- Keep Go dependencies at zero; do not add external Go modules unless necessary.
- Keep `web/pnpm-lock.yaml` in sync with `web/package.json`; use pnpm.
- TypeScript is pinned to 6.0.3 because typescript-eslint does not support TypeScript 7 yet.
- Tests live beside packages (`internal/*/*_test.go`) and use `httptest` with injectable `openai.Handler.apiBaseValidator` / `openai.HandlerOptions.HTTPClientFactory` and `oauth.Options{TokenURL, RevokeURL, HTTPClientFactory}` to mock Google endpoints.
- Reference plugin test scenarios are ported into Go tests across `internal/oauth`, `internal/interactions`, `internal/openai`, and `internal/server`; keep them passing when changing protocol behavior.
- Detailed configuration, API fields, error formatting, and security notes are documented in `README.md`.

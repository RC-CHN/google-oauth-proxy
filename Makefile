BINARY ?= bin/google-oauth-proxy
IMAGE ?= google-oauth-proxy
VERSION := $(shell tr -d '[:space:]' < VERSION)
VERSION_TAG := v$(VERSION)

DEFAULT_CLIENT_ID ?=
DEFAULT_CLIENT_SECRET ?=
DEFAULT_USER_AGENT ?=
DEFAULT_ACCEPT ?=

GO_LDFLAGS := -s -w -X main.version=$(VERSION_TAG) -X 'google-oauth-proxy/internal/config.DefaultClientID=$(DEFAULT_CLIENT_ID)' -X 'google-oauth-proxy/internal/config.DefaultClientSecret=$(DEFAULT_CLIENT_SECRET)' -X 'google-oauth-proxy/internal/config.DefaultUserAgent=$(DEFAULT_USER_AGENT)' -X 'google-oauth-proxy/internal/config.DefaultAccept=$(DEFAULT_ACCEPT)'

.PHONY: web build docker release test test-race lint lint-go lint-web clean

web:
	cd web && pnpm install --frozen-lockfile && pnpm build

build: web
	go build -trimpath -ldflags "$(GO_LDFLAGS)" -o $(BINARY) ./cmd/google-oauth-proxy

docker:
	docker build \
		--build-arg VERSION=$(VERSION_TAG) \
		--build-arg DEFAULT_CLIENT_ID='$(DEFAULT_CLIENT_ID)' \
		--build-arg DEFAULT_CLIENT_SECRET='$(DEFAULT_CLIENT_SECRET)' \
		--build-arg DEFAULT_USER_AGENT='$(DEFAULT_USER_AGENT)' \
		--build-arg DEFAULT_ACCEPT='$(DEFAULT_ACCEPT)' \
		-t $(IMAGE):$(VERSION_TAG) -t $(IMAGE):latest .

release:
	./scripts/release.sh $(NEXT_VERSION)

test: web
	go test ./...

test-race: web
	go test -race ./...

lint: lint-go lint-web

lint-go: web
	test -z "$$(gofmt -l cmd internal web/embed.go)"
	go vet ./...
	@if command -v staticcheck >/dev/null 2>&1; then staticcheck ./...; else echo "staticcheck not installed; skipped"; fi

lint-web:
	cd web && pnpm lint && pnpm typecheck

clean:
	rm -rf bin

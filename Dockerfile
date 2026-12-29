FROM node:24-alpine AS webbuild
WORKDIR /src
RUN npm install -g pnpm@11.15.1
COPY VERSION ./
COPY web ./web
WORKDIR /src/web
RUN pnpm install --frozen-lockfile && pnpm build

FROM golang:1.26-alpine AS gobuild
WORKDIR /src
ARG VERSION=dev
ARG DEFAULT_CLIENT_ID=""
ARG DEFAULT_CLIENT_SECRET=""
ARG DEFAULT_USER_AGENT=""
ARG DEFAULT_ACCEPT=""
COPY go.mod ./
COPY cmd ./cmd
COPY internal ./internal
COPY web/embed.go ./web/
COPY --from=webbuild /src/web/dist ./web/dist
RUN CGO_ENABLED=0 go build -trimpath \
      -ldflags "-s -w -X main.version=${VERSION} -X 'google-oauth-proxy/internal/config.DefaultClientID=${DEFAULT_CLIENT_ID}' -X 'google-oauth-proxy/internal/config.DefaultClientSecret=${DEFAULT_CLIENT_SECRET}' -X 'google-oauth-proxy/internal/config.DefaultUserAgent=${DEFAULT_USER_AGENT}' -X 'google-oauth-proxy/internal/config.DefaultAccept=${DEFAULT_ACCEPT}'" \
      -o /out/google-oauth-proxy ./cmd/google-oauth-proxy \
    && mkdir -p /out/data

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=gobuild --chown=nonroot:nonroot /out/google-oauth-proxy /usr/local/bin/google-oauth-proxy
COPY --from=gobuild --chown=nonroot:nonroot /out/data /data
WORKDIR /data
VOLUME ["/data"]
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/google-oauth-proxy"]
CMD ["-listen", "0.0.0.0:8080", "-data-dir", "/data"]

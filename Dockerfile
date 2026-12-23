# syntax=docker/dockerfile:1

FROM --platform=$BUILDPLATFORM golang:1.24-alpine AS builder

ARG TARGETOS=linux
ARG TARGETARCH
ARG VERSION=dev

RUN apk add --no-cache ca-certificates

WORKDIR /src
COPY go.mod ./
COPY cmd/ ./cmd/
COPY internal/ ./internal/

RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath \
    -ldflags="-s -w -X main.version=${VERSION}" \
    -o /out/jmap-mcp ./cmd/jmap-mcp

FROM scratch

LABEL org.opencontainers.image.title="jmap-mcp" \
      org.opencontainers.image.description="Folder-scoped, read-only JMAP MCP server (RFC 8620/8621)" \
      org.opencontainers.image.source="https://github.com/SteVwonder/jmap-mcp" \
      org.opencontainers.image.licenses="AGPL-3.0-or-later"

COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder /out/jmap-mcp /jmap-mcp

USER 65532:65532
EXPOSE 8080

HEALTHCHECK --interval=30s --timeout=5s --start-period=5s --retries=3 \
    CMD ["/jmap-mcp", "--healthcheck"]

ENTRYPOINT ["/jmap-mcp"]

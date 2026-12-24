# syntax=docker/dockerfile:1

FROM golang:1.27.5-bookworm AS builder

WORKDIR /src
COPY go.mod ./
COPY cmd/ ./cmd/
COPY internal/ ./internal/

# The race detector needs cgo; the shipped binary is built without it.
RUN CGO_ENABLED=1 GOOS=linux go test -race ./... \
    && CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/agent-skills-mcp ./cmd/agent-skills-mcp

FROM gcr.io/distroless/static-debian13:nonroot

COPY --from=builder /out/agent-skills-mcp /agent-skills-mcp

EXPOSE 8080
USER nonroot:nonroot

# The server listens only after the first sync of all marketplaces, hence the start period.
HEALTHCHECK --interval=30s --timeout=5s --start-period=120s --start-interval=2s --retries=3 \
    CMD ["/agent-skills-mcp", "healthcheck"]

ENTRYPOINT ["/agent-skills-mcp"]

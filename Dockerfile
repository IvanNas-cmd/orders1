# syntax=docker/dockerfile:1

FROM golang:1.26-alpine AS builder

WORKDIR /src

COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download

COPY . .
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=linux go build \
    -trimpath \
    -ldflags="-s -w" \
    -o /out/orders ./cmd/orders

FROM gcr.io/distroless/static-debian12:nonroot

COPY --from=builder /out/orders /orders

EXPOSE 8080 9090

HEALTHCHECK --interval=10s --timeout=2s --start-period=5s --retries=3 \
    CMD ["/orders", "healthcheck"]

USER nonroot:nonroot

ENTRYPOINT ["/orders"]

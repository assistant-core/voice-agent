# ============================================
# Stage 1: Builder — one static binary
# ============================================
FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS builder

ARG TARGETOS TARGETARCH

WORKDIR /src

COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download

COPY . .
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w" -o /character-server .

# ============================================
# Stage 2: Production — the binary and CA certificates
# ============================================
FROM gcr.io/distroless/static-debian12:nonroot

COPY --from=builder /character-server /character-server

EXPOSE 8080

ENTRYPOINT ["/character-server"]

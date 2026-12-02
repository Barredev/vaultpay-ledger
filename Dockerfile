# syntax=docker/dockerfile:1

# --- Stage 1: Build static Go binary ---
FROM golang:1.27-alpine AS builder

WORKDIR /src

# Download Go modules first so dependency layers stay cached across code edits.
COPY go.mod go.sum ./
RUN go mod download

COPY . .

RUN CGO_ENABLED=0 GOOS=linux go build \
    -trimpath \
    -ldflags="-s -w" \
    -o /out/vaultpay-api \
    ./cmd/api

# --- Stage 2: Minimal non-root runtime image ---
FROM alpine:3.21

RUN apk add --no-cache ca-certificates tzdata \
    && addgroup -S vaultpay \
    && adduser -S -G vaultpay -H -s /sbin/nologin vaultpay

WORKDIR /app
COPY --from=builder /out/vaultpay-api /app/vaultpay-api

USER vaultpay

EXPOSE 8080

HEALTHCHECK --interval=10s --timeout=3s --start-period=5s --retries=3 \
    CMD wget -qO- http://127.0.0.1:8080/health >/dev/null 2>&1 || exit 1

ENTRYPOINT ["/app/vaultpay-api"]

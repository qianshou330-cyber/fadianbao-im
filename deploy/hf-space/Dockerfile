# Hugging Face Spaces Free Tier (2 vCPU / 16 GB RAM, port 7860)
# Single-container FaDianBao v3.0 Go REST API + Native WebSocket Hub + Embedded Admin Console (/admin/)
FROM golang:1.24-alpine AS builder
WORKDIR /src
RUN apk add --no-cache git ca-certificates
COPY server/go.mod server/go.sum* ./
RUN go mod download
COPY server/ ./
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/im-api ./cmd/server

FROM alpine:3.21
RUN apk add --no-cache ca-certificates tzdata wget
WORKDIR /app
COPY --from=builder /out/im-api /app/im-api
RUN mkdir -p /data/media && chmod -R 777 /data

ENV HTTP_ADDR=":7860" \
    PORT="7860" \
    WUKONG_API_URL="" \
    DATA_FILE="/data/state.json" \
    MEDIA_DIR="/data/media" \
    SEED_TEST_ACCOUNTS="true" \
    TEST_ACCOUNT_PASSWORD="Test123456!" \
    ADMIN_USERNAME="admin" \
    ADMIN_PASSWORD="Admin123456!" \
    REGISTER_REQUIRE_INVITE="false" \
    CORS_ORIGINS="*"

EXPOSE 7860
ENTRYPOINT ["/app/im-api"]

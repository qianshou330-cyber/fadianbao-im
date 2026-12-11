FROM golang:1.24-alpine AS builder
WORKDIR /src
RUN apk add --no-cache git ca-certificates
COPY go.mod go.sum* ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/im-api ./cmd/server

FROM alpine:3.21
RUN apk add --no-cache ca-certificates tzdata wget ffmpeg
WORKDIR /app
COPY --from=builder /out/im-api /app/im-api
RUN mkdir -p /data/media
EXPOSE 8080
ENTRYPOINT ["/app/im-api"]

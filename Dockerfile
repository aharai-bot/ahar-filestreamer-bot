FROM golang:1.25-alpine3.21 AS builder
WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -o /fsb -ldflags="-w -s" ./cmd/fsb

FROM alpine:3.21
# yt-dlp, ffmpeg and aria2 are the engines the Go code drives; node solves YouTube's JS challenges
RUN apk add --no-cache ca-certificates tzdata python3 py3-pip ffmpeg aria2 nodejs \
 && python3 -m venv /opt/yt && /opt/yt/bin/pip install --no-cache-dir "yt-dlp[default]"
ENV PATH="/opt/yt/bin:$PATH"
WORKDIR /app
COPY --from=builder /fsb /app/fsb
EXPOSE 8080
ENTRYPOINT ["/app/fsb", "run"]

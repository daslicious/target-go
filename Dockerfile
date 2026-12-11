FROM golang:1.25-alpine AS builder

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .

ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/target-cli ./cmd/target-cli


FROM alpine:3.21

RUN apk add --no-cache ca-certificates tzdata \
    && addgroup -g 1000 app \
    && adduser -u 1000 -G app -h /home/app -s /sbin/nologin -D app \
    && mkdir -p /home/app/.config/target-go \
    && chown -R app:app /home/app

COPY --from=builder /out/target-cli /usr/local/bin/target-cli

ENV HOME="/home/app" \
    TARGET_SESSION_DIR="/home/app/.config/target-go"

USER app
WORKDIR /home/app

EXPOSE 8000

ENTRYPOINT ["target-cli"]
CMD ["mcp", "-transport", "streamable-http", "-host", "0.0.0.0", "-port", "8000"]

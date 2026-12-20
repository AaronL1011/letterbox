# syntax=docker/dockerfile:1.7

FROM golang:1.26 AS builder
WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 go run ./cmd/webbuild && \
    CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/letterbox ./cmd/app

FROM gcr.io/distroless/static-debian12:nonroot
WORKDIR /app

COPY --from=builder /out/letterbox /usr/local/bin/letterbox
COPY --from=builder /src/web/dist /app/web/dist

ENV APP_ENV=prod \
    APP_ADDR=0.0.0.0:8080 \
    APP_DATA_DIR=/var/lib/letterbox \
    APP_WEB_DIR=/app/web/dist

VOLUME ["/var/lib/letterbox"]
EXPOSE 8080

ENTRYPOINT ["/usr/local/bin/letterbox"]

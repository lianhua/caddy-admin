# 多阶段构建：最终镜像只有静态二进制 + 少量系统工具
FROM --platform=$BUILDPLATFORM golang:1.23-alpine AS builder
ARG TARGETOS
ARG TARGETARCH
ARG TARGETVARIANT
WORKDIR /src
COPY go.mod main.go ./
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH:-amd64} GOARM=${TARGETVARIANT#v} go build -trimpath -ldflags="-s -w" -o /out/caddy-admin .

FROM alpine:3.20
# util-linux：提供 nsenter，容器内管理宿主机 systemd 版 Caddy 时需要
# iproute2：提供 ss，用于 systemd 模式列出宿主机监听端口
# tzdata：日志时间按本地时区显示
# Docker 版 Caddy 直接走 /var/run/docker.sock 的 Engine API，不再需要 docker-cli
RUN apk add --no-cache ca-certificates util-linux iproute2 tzdata
WORKDIR /app
COPY --from=builder /out/caddy-admin /app/caddy-admin
COPY public /app/public
RUN mkdir -p /app/data && chmod 700 /app/data

ENV CADDY_ADMIN_PORT=8760 \
    CADDY_ADMIN_DATA_DIR=/app/data \
    CADDY_HOST_ROOT=/host \
    TZ=Asia/Shanghai

VOLUME ["/app/data"]
EXPOSE 8760
ENTRYPOINT ["/app/caddy-admin"]

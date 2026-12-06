# 多阶段构建：不需要宿主机装 Go，飞牛 / 群晖 / Debian 都能直接 docker build
#
# 构建命令（在「影视管理平台」根目录执行）：
#   docker build -f deploy/Dockerfile -t nasmanager:latest .
#
# 或者用 docker compose（见 deploy/docker-compose.yml）

# ---------- 1. 编译 ----------
FROM golang:1.24-alpine AS build

ENV GOPROXY=https://goproxy.cn,direct \
    CGO_ENABLED=0 \
    GOOS=linux

WORKDIR /src
COPY src/go.mod src/go.sum ./
RUN go mod download

COPY src/ ./
RUN go build -trimpath -ldflags="-s -w" -o /out/gateway .

# ---------- 2. 取证书和时区 ----------
FROM alpine:3.20 AS base
RUN apk add --no-cache ca-certificates tzdata

# ---------- 3. 最终镜像（约 10 MB）----------
FROM scratch

COPY --from=base /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=base /usr/share/zoneinfo/Asia/Shanghai /usr/share/zoneinfo/Asia/Shanghai

ENV SSL_CERT_FILE=/etc/ssl/certs/ca-certificates.crt \
    TZ=Asia/Shanghai

COPY --from=build /out/gateway /gateway

# 9527 = 管理界面 / strm 播放入口
# 18096 = Emby 播放反代
EXPOSE 9527 18096

HEALTHCHECK --interval=30s --timeout=5s --start-period=5s --retries=3 \
  CMD ["/gateway", "-healthcheck"]

ENTRYPOINT ["/gateway"]

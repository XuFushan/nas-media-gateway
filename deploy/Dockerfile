# 多阶段构建：宿主机不需要装 Go，Docker 内编译
#
# 用法（在仓库根目录执行，源码就在根目录、没有 src/ 子目录）：
#   docker build -f deploy/Dockerfile -t nasmanager:latest .
#
# 也可以直接用 docker compose（见 deploy/docker-compose.yml）。

# ---------- 1. 编译 ----------
FROM golang:1.24-alpine AS build

ENV GOPROXY=https://goproxy.cn,direct \
    CGO_ENABLED=0 \
    GOOS=linux

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download

COPY *.go ./
COPY web ./web
RUN go build -trimpath -ldflags="-s -w" -o /out/gateway .

# ---------- 2. 取证书和时区 ----------
FROM alpine:3.20 AS base
RUN apk add --no-cache ca-certificates tzdata

# ---------- 3. 最终镜像（约 11 MB） ----------
FROM scratch

COPY --from=base /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=base /usr/share/zoneinfo/Asia/Shanghai /usr/share/zoneinfo/Asia/Shanghai

ENV SSL_CERT_FILE=/etc/ssl/certs/ca-certificates.crt \
    TZ=Asia/Shanghai

COPY --from=build /out/gateway /gateway

# 9527 = 管理界面 / strm 播放入口（可用 PORT 覆盖）
# 18096 = Emby 播放反代（可在配置里关闭）
EXPOSE 9527 18096

HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
  CMD ["/gateway", "-healthcheck"]

ENTRYPOINT ["/gateway"]

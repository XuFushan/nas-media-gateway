#!/usr/bin/env bash
# 在 NAS 上一键构建并启动 NAS 管理
# 用法: sudo bash build.sh
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SRC="$HERE/../src"
APP=/data/app/gateway-go
IMG=nasmanager:dev

echo "==> [1/5] 检查工具链"
if ! command -v go >/dev/null 2>&1; then
  echo "安装 golang-go ..."
  DEBIAN_FRONTEND=noninteractive apt-get install -y -qq golang-go
fi
go version

if ! command -v docker >/dev/null 2>&1; then
  echo "未检测到 docker，请先安装 Docker CE"; exit 1
fi

echo "==> [2/5] 同步源码到 $APP"
mkdir -p "$APP"
cp -r "$SRC"/. "$APP"/

echo "==> [3/5] 编译静态二进制"
cd "$APP"
export CGO_ENABLED=0 GOOS=linux GOARCH=amd64
export GOPROXY=https://goproxy.cn,direct GOFLAGS=-mod=mod
go vet ./...
go build -trimpath -ldflags="-s -w" -o gateway .
ls -lh gateway

echo "==> [4/5] 准备镜像构建上下文"
cp /etc/ssl/certs/ca-certificates.crt .
mkdir -p zoneinfo/Asia
cp /usr/share/zoneinfo/Asia/Shanghai zoneinfo/Asia/Shanghai

echo "==> [5/5] 构建并启动"
docker build -q -t "$IMG" .
cd /data/app
sed -i "s|image: nasmanager:.*|image: $IMG|" docker-compose.yml
docker compose up -d --force-recreate gateway
sleep 3
curl -s -m 5 -o /dev/null -w "健康检查: %{http_code}\n" http://127.0.0.1:9527/health
echo "完成。访问 http://<NAS-IP>:9527"

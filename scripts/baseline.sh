#!/usr/bin/env bash
# 行为基线快照：重构前后各跑一次，diff 两份文件，只应有版本号/时间戳差异
#
# 用法（在 NAS 上执行）：
#   bash scripts/baseline.sh > baseline-before.txt
#   ...改动后...
#   bash scripts/baseline.sh > baseline-after.txt
#   diff baseline-before.txt baseline-after.txt
#
# 输出里的直链签名、token、cookie 一律脱敏，不会落盘。

BASE="${BASE:-http://127.0.0.1:9527}"
PROXY="${PROXY:-http://127.0.0.1:18096}"
STRM_DIR="${STRM_DIR:-/data/strm}"
CURL_TIMEOUT="${CURL_TIMEOUT:-10}"

AUTH=()
if [ -n "${SMOKE_USER:-}" ]; then
  AUTH=(-u "${SMOKE_USER}:${SMOKE_PASS:-}")
fi

# 登录页启用时，先拿一个会话 Cookie，否则后面全是 302
JAR="$(mktemp -t ngw-baseline.XXXXXX 2>/dev/null || mktemp)"
trap 'rm -f "$JAR"' EXIT
if [ -n "${SMOKE_USER:-}" ]; then
  curl -s -m "$CURL_TIMEOUT" -o /dev/null -c "$JAR" \
    --data-urlencode "user=${SMOKE_USER}" --data-urlencode "pass=${SMOKE_PASS:-}" \
    "$BASE/login" 2>/dev/null
fi

# 脱敏：删掉所有 URL 里的 query，删掉形如长串签名的值
sanitize() {
  sed -E \
    -e 's#(\?)[^ "]{8,}#\1<redacted>#g' \
    -e 's#(sign|token|pick_code|signature|k)=[^&" ]+#\1=<redacted>#g' \
    -e 's#(https?://[^/"]+/)[^" ]*\[REDACTED\][^" ]*#\1<redacted>#g'
}

echo "== baseline =="
echo "time: $(date -u '+%Y-%m-%dT%H:%M:%SZ')"
echo "base: $BASE"
echo "proxy: $PROXY"
echo

echo "== version =="
curl -s -m "$CURL_TIMEOUT" -b "$JAR" "${AUTH[@]}" "$BASE/" | grep -o 'v[0-9][0-9A-Za-z.-]* · Go[^<]*' | head -1
curl -s -m "$CURL_TIMEOUT" -b "$JAR" "${AUTH[@]}" "$BASE/manual.html" | grep -o '版本 v[0-9][0-9A-Za-z.-]*' | head -1
echo

echo "== health =="
curl -s -m "$CURL_TIMEOUT" -b "$JAR" "${AUTH[@]}" "$BASE/health"
echo

echo "== config (masked by server) =="
curl -s -m "$CURL_TIMEOUT" -b "$JAR" "${AUTH[@]}" "$BASE/api/config" |
  python3 -c '
import json,sys
d=json.load(sys.stdin)
for k in sorted(d):
    if k in ("cookies","emby"):
        print(k+":")
        for item in (d[k] if isinstance(d[k],list) else []):
            print("  "+json.dumps(item, ensure_ascii=False, sort_keys=True))
    else:
        print(k+": "+json.dumps(d[k], ensure_ascii=False, sort_keys=True))
' | sanitize
echo

echo "== status =="
curl -s -m "$CURL_TIMEOUT" -b "$JAR" "${AUTH[@]}" "$BASE/api/status" |
  python3 -c '
import json,sys
d=json.load(sys.stdin)
for k in sorted(d):
    print(k+": "+json.dumps(d[k], ensure_ascii=False, sort_keys=True))
' | sanitize
echo

# 找一个 pickcode
PC="${PICKCODE:-}"
if [ -z "$PC" ]; then
  f=$(find "$STRM_DIR" -maxdepth 4 -name '*.strm' -print -quit 2>/dev/null)
  [ -n "$f" ] && PC=$(head -c 512 "$f" | sed -n 's#.*/[a-z]*/\([A-Za-z0-9]\{6,\}\)\.[A-Za-z0-9]\{2,4\}.*#\1#p' | head -1)
fi

if [ -n "$PC" ]; then
  echo "== strm sample =="
  echo "pickcode: $PC"
  echo "content: $(head -c 512 "$(find "$STRM_DIR" -maxdepth 4 -name '*.strm' -print -quit 2>/dev/null)" 2>/dev/null | sanitize)"
  echo

  echo "== /play response headers =="
  curl -s -m "$CURL_TIMEOUT" -o /dev/null -D - -b "$JAR" "${AUTH[@]}" "$BASE/play/$PC.mkv" |
    grep -iE '^(HTTP/|Location|Content-Type|Cache-Control|Pragma|Expires|Referrer-Policy|Content-Length)' |
    sort | sanitize
  echo

  echo "== /play status =="
  curl -s -m "$CURL_TIMEOUT" -o /dev/null -w 'code=%{http_code}\n' -b "$JAR" "${AUTH[@]}" "$BASE/play/$PC.mkv"
  echo

  echo "== /stream response headers =="
  curl -s -m 30 -r 0-1023 -o /dev/null -D - -b "$JAR" "${AUTH[@]}" "$BASE/stream/$PC.mkv" |
    grep -iE '^(HTTP/|Content-Type|Content-Length|Content-Range|Accept-Ranges|ETag)' |
    sort | sanitize
  echo
else
  echo "== strm sample =="
  echo "(找不到 pickcode，跳过播放相关)"
  echo
fi

echo "== proxy headers =="
curl -s -m "$CURL_TIMEOUT" -o /dev/null -D - -b "$JAR" "${AUTH[@]}" "$PROXY/" |
  grep -iE '^(HTTP/|Content-Type|Content-Length|X-Powered-By)' | sort | sanitize
echo

echo "== proxy injection =="
# Emby 根路径会 302 到 web/index.html，需跟随跳转才能看到注入
curl -sL -m "$CURL_TIMEOUT" -b "$JAR" "${AUTH[@]}" "$PROXY/" | grep -c 'localplayer.js' | sed 's/^/localplayer_script_occurrences: /'
echo

echo "== log sample (last 5, sanitized) =="
LOG=$(find /data/app/gateway/logs -name '*.log' -print 2>/dev/null | sort | tail -1)
[ -n "$LOG" ] && tail -5 "$LOG" | sed -E 's/^[0-9-]+ [0-9:]+ //' | sanitize
echo

echo "== end =="

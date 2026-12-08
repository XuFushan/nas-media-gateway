#!/usr/bin/env bash
# 冒烟测试：v2.0 基线验收（B01–B13）
#
# 用法（在 NAS 上执行）：
#   bash scripts/smoke.sh
#   BASE=http://127.0.0.1:9527 PROXY=http://127.0.0.1:18096 bash scripts/smoke.sh
#   SMOKE_USER=admin SMOKE_PASS=****** bash scripts/smoke.sh    # 登录页已启用时必填
#
# 可选环境变量：
#   SMOKE_USER / SMOKE_PASS   管理面板登录账号（登录页或 BasicAuth）
#   PICKCODE                  指定一个 pickcode（默认从 /data/strm 里第一个 .strm 自动取）
#   STRM_DIR                  默认 /data/strm
#   SMOKE_BIN                 B13 临时实例用的二进制，默认 ./gateway
#   SMOKE_BAN_PORT            B13 临时实例端口，默认 19527
#
# B12/B13 只在「登录页已启用」时执行；未启用时跳过（记为 SKIP，不计入失败）。
#
# 退出码：0 = 全部通过，1 = 有失败

BASE="${BASE:-http://127.0.0.1:9527}"
PROXY="${PROXY:-http://127.0.0.1:18096}"
STRM_DIR="${STRM_DIR:-/data/strm}"
CURL_TIMEOUT="${CURL_TIMEOUT:-10}"
SMOKE_USER="${SMOKE_USER:-}"
SMOKE_PASS="${SMOKE_PASS:-}"

AUTH=()
if [ -n "${SMOKE_USER:-}" ] && [ -n "${SMOKE_BASIC:-}" ]; then
  AUTH=(-u "${SMOKE_USER}:${SMOKE_PASS:-}")
fi

JAR="$(mktemp -t ngw-smoke.XXXXXX 2>/dev/null || mktemp)"
cleanup() { rm -f "$JAR"; }
trap cleanup EXIT

PASS=0
FAIL=0
SKIP=0
FAILED=()
SKIPPED=()

ok() { PASS=$((PASS + 1)); printf "  PASS  %-30s %s\n" "$1" "${2:-}"; }
no() { FAIL=$((FAIL + 1)); FAILED+=("$1"); printf "  FAIL  %-30s %s\n" "$1" "${2:-}"; }
skip() { SKIP=$((SKIP + 1)); SKIPPED+=("$1"); printf "  SKIP  %-30s %s\n" "$1" "${2:-}"; }

get() { curl -s -m "$CURL_TIMEOUT" -b "$JAR" "${AUTH[@]}" "$1" 2>/dev/null; }
code() { curl -s -m "$CURL_TIMEOUT" -b "$JAR" "${AUTH[@]}" -o /dev/null -w '%{http_code}' "$1" 2>/dev/null; }

echo "冒烟测试  $(date '+%Y-%m-%d %H:%M:%S')"
echo "  BASE=$BASE"
echo "  PROXY=$PROXY"

# 登录页已启用时先拿会话；未启用则后续请求不带 Cookie，行为与旧版一致
LOGIN_ON=0
if [ -n "$SMOKE_USER" ]; then
  login_page_code=$(curl -s -m "$CURL_TIMEOUT" -o /dev/null -w '%{http_code}' "$BASE/login" 2>/dev/null)
  if [ "$login_page_code" = "200" ]; then
    LOGIN_ON=1
    curl -s -m "$CURL_TIMEOUT" -o /dev/null -c "$JAR" \
      --data-urlencode "user=${SMOKE_USER}" --data-urlencode "pass=${SMOKE_PASS}" \
      "$BASE/login" 2>/dev/null
  fi
fi
echo "  登录页=$([ "$LOGIN_ON" = "1" ] && echo 已启用 || echo 未启用)"
echo

# ---------- B01 ----------
c=$(code "$BASE/health")
[ "$c" = "200" ] && ok B01_health 200 || no B01_health "HTTP $c"

# ---------- B02 ----------
body=$(get "$BASE/api/config")
if printf '%s' "$body" | python3 -c '
import json,sys
d=json.load(sys.stdin)
need=["provider","cookies","emby"]
miss=[k for k in need if k not in d]
# 定时配置：要么是嵌套 schedule，要么是扁平 gen_* 键
has_sched = ("schedule" in d) or ("gen_mode" in d)
sys.exit(0 if not miss and has_sched else 1)
' 2>/dev/null; then
  ok B02_config_fields "provider/cookies/emby/定时"
else
  no B02_config_fields "字段缺失或返回非 JSON"
fi

# ---------- B03 ----------
body=$(get "$BASE/api/status")
if printf '%s' "$body" | python3 -c '
import json,sys
d=json.load(sys.stdin)
sys.exit(0 if "strm_count" in d else 1)
' 2>/dev/null; then
  ok B03_status_strm_count "$(printf '%s' "$body" | python3 -c 'import json,sys;print(json.load(sys.stdin)["strm_count"])' 2>/dev/null)"
else
  no B03_status_strm_count "缺 strm_count"
fi

# ---------- B04 ----------
body=$(get "$BASE/manual.html")
ver=$(printf '%s' "$body" | grep -o 'id="manVer"[^>]*>[^<]*' | sed 's/.*>//' | head -1)
[ -n "$ver" ] && ok B04_manual "$ver" || no B04_manual "无版本号"

# ---------- 取一个 pickcode / 一条播放地址 ----------
PC="${PICKCODE:-}"
PLAYURL="${PLAY_URL:-}"
STRMFILE=""
if [ -z "$PC" ]; then
  f=$(find "$STRM_DIR" -maxdepth 4 -name '*.strm' -print -quit 2>/dev/null)
  if [ -n "$f" ]; then
    STRMFILE="$f"
    content=$(head -c 4096 "$f" 2>/dev/null)
    # 兼容两种 strm：/play/<pickcode> 与 /p/<hash>[.ext][?k=]
    PLAYURL=$(printf '%s' "$content" | sed -n 's#^https\?://[^/]*\(/.*\)$#\1#p' | head -1)
    PLAYURL=$(printf '%s' "$PLAYURL" | tr -d '\r\n')
    PC=$(printf '%s' "$content" | sed -n 's#.*/[a-z]*/\([A-Za-z0-9]\{6,\}\)\.[A-Za-z0-9]\{2,4\}.*#\1#p' | head -1)
  fi
fi
if [ -z "$PLAYURL" ] && [ -n "$PC" ]; then
  PLAYURL="/play/$PC.mkv"
fi
# strm 里的路径是原样中文/空格，curl 不接受裸空格：按客户端行为编码后再请求
if [ -n "$PLAYURL" ]; then
  PLAYURL=$(python3 - "$PLAYURL" <<'PY'
import sys, urllib.parse
u = sys.argv[1]
p = urllib.parse.urlsplit(u)
print(urllib.parse.urlunsplit(("", "", urllib.parse.quote(p.path, safe="/:@!$&'()*+,;=~"), p.query, "")))
PY
)
fi

if [ -z "$PLAYURL" ]; then
  no B05_play_302 "找不到可播放的 strm（可用 PICKCODE=xxx 指定）"
  no B06_stream_1mb "同上"
else
  # ---------- B05 ----------
  out=$(curl -s -m "$CURL_TIMEOUT" -b "$JAR" "${AUTH[@]}" -o /dev/null -w '%{http_code}|%{redirect_url}' "$BASE$PLAYURL" 2>/dev/null)
  hc=${out%%|*}
  loc=${out#*|}
  if [ "$hc" = "302" ] && printf '%s' "$loc" | grep -q '115cdn.net'; then
    ok B05_play_302 "302 → $(printf '%s' "$loc" | cut -d/ -f3)（$(printf '%s' "$PLAYURL" | cut -d/ -f2)）"
  else
    no B05_play_302 "HTTP $hc loc=${loc:0:60} url=$PLAYURL"
  fi

  # ---------- B06 中转模式已下线（/stream 必须 404） ----------
  # 新格式的 strm 里没有 pickcode，用一个不存在的标识即可：/stream/ 对任何路径都必须是 404
  c=$(code "$BASE/stream/${PC:-notexist}.mkv")
  if [ "$c" = "404" ]; then
    ok B06_stream_removed "已下线（404）"
  else
    no B06_stream_removed "期望 404，实际 $c"
  fi
fi
# ---------- B07 ----------
c=$(code "$PROXY/localplayer.js")
[ "$c" = "200" ] && ok B07_proxy_localplayer 200 || no B07_proxy_localplayer "HTTP $c"

# ---------- B08 ----------
# Emby 根路径通常 302 到 web/index.html，跟随跳转后看最终状态
c=$(curl -sL -m "$CURL_TIMEOUT" -b "$JAR" "${AUTH[@]}" -o /dev/null -w '%{http_code}' "$PROXY/" 2>/dev/null)
[ "$c" = "200" ] && ok B08_proxy_root "跟随后 200" || no B08_proxy_root "HTTP $c"

# ---------- B09 配置保存后回读一致（写回相同值，不改配置） ----------
cur=$(get "$BASE/api/config" |
  python3 -c 'import json,sys;d=json.load(sys.stdin);print("true" if d.get("prune") else "false")' 2>/dev/null)
if [ -z "$cur" ]; then
  no B09_config_roundtrip "读不到 prune"
else
  curl -s -m "$CURL_TIMEOUT" -b "$JAR" "${AUTH[@]}" -X POST -H 'Content-Type: application/json' \
    -d "{\"prune\":$cur}" "$BASE/api/config" >/dev/null 2>&1
  back=$(get "$BASE/api/config" |
    python3 -c 'import json,sys;d=json.load(sys.stdin);print("true" if d.get("prune") else "false")' 2>/dev/null)
  [ "$cur" = "$back" ] && ok B09_config_roundtrip "prune=$cur 回读一致" || no B09_config_roundtrip "写入 $cur 回读 $back"
fi

# ---------- B10 ----------
body=$(get "$BASE/api/logs/days")
if printf '%s' "$body" | python3 -c '
import json,sys
d=json.load(sys.stdin)
sys.exit(0 if d.get("ok") and d.get("days") else 1)
' 2>/dev/null; then
  ok B10_logs_days "$(printf '%s' "$body" | python3 -c 'import json,sys;print(len(json.load(sys.stdin)["days"]))' 2>/dev/null) 天"
else
  no B10_logs_days "无日志文件或返回异常"
fi

# ---------- B11 播放自检（/play → 302 → CDN） ----------
body=$(curl -s -m 40 -b "$JAR" "${AUTH[@]}" "$BASE/api/selftest/play" 2>/dev/null)
if printf '%s' "$body" | python3 -c '
import json,sys
d=json.load(sys.stdin)
sys.exit(0 if d.get("ok") and len(d.get("steps") or []) >= 3 else 1)
' 2>/dev/null; then
  ok B11_selftest "$(printf '%s' "$body" | python3 -c 'import json,sys;d=json.load(sys.stdin);print(len(d["steps"]))') 步全通"
else
  no B11_selftest "$(printf '%s' "$body" | head -c 120)"
fi

# ---------- B12 登录（未登录拦截 / 错误密码 / 登录成功 / 带会话可用） ----------
if [ "$LOGIN_ON" != "1" ]; then
  skip B12_login "登录页未启用（SMOKE_USER/SMOKE_PASS 未提供或登录未开启）"
else
  b12jar=$(mktemp -t ngw-b12.XXXXXX 2>/dev/null || mktemp)
  cpage=$(curl -s -m "$CURL_TIMEOUT" -o /dev/null -w '%{http_code}' "$BASE/login" 2>/dev/null)
  cunauth=$(curl -s -m "$CURL_TIMEOUT" -o /dev/null -w '%{http_code}' "$BASE/api/config" 2>/dev/null)
  wrongpass="smoke-wrong-$$-$(date +%s)"
  cbad=$(curl -s -m "$CURL_TIMEOUT" -o /dev/null -w '%{http_code}' \
    --data-urlencode "user=${SMOKE_USER}" --data-urlencode "pass=${wrongpass}" "$BASE/login" 2>/dev/null)
  clogin=$(curl -s -m "$CURL_TIMEOUT" -o /dev/null -w '%{http_code}' -c "$b12jar" \
    --data-urlencode "user=${SMOKE_USER}" --data-urlencode "pass=${SMOKE_PASS}" "$BASE/login" 2>/dev/null)
  havesess=0
  grep -q 'ngw_sess' "$b12jar" 2>/dev/null && havesess=1
  cauth=$(curl -s -m "$CURL_TIMEOUT" -o /dev/null -w '%{http_code}' -b "$b12jar" "$BASE/api/config" 2>/dev/null)
  rm -f "$b12jar"
  if [ "$cpage" = "200" ] && [ "$cunauth" = "401" ] && [ "$cbad" = "401" ] \
     && [ "$clogin" = "302" ] && [ "$havesess" = "1" ] && [ "$cauth" = "200" ]; then
    ok B12_login "未登录 401 / 错误密码 401 / 登录 302 / 会话可用"
  else
    no B12_login "page=$cpage unauth=$cunauth bad=$cbad login=$clogin cookie=$havesess auth=$cauth"
  fi
fi

# ---------- B13 连错 5 次封禁（临时实例，不碰生产 bans.json） ----------
# 局域网 IP 永不封禁，所以只能起一个 trust_proxy=true 的临时实例，
# 用 TEST-NET-3 保留地址 203.0.113.9 冒充公网来源来验证。
if [ "$LOGIN_ON" != "1" ]; then
  skip B13_ban "登录页未启用"
else
  BIN="${SMOKE_BIN:-./gateway}"
  PORT_BAN="${SMOKE_BAN_PORT:-19527}"
  if [ ! -x "$BIN" ]; then
    no B13_ban "找不到可执行文件 $BIN（先 go build -o gateway .）"
  elif ss -lnt 2>/dev/null | grep -q ":$PORT_BAN "; then
    no B13_ban "端口 $PORT_BAN 已被占用（换 SMOKE_BAN_PORT）"
  else
    TDIR=$(mktemp -d 2>/dev/null || mktemp -d -t ngw-ban)
    mkdir -p "$TDIR/strm"
    cat > "$TDIR/config.json" <<EOF
{
  "http": {"host": "127.0.0.1", "port": $PORT_BAN},
  "strm": {"out_dir": "$TDIR/strm"},
  "schedule": {"mode": "off"},
  "watch": {"enabled": false},
  "log": {"retain_days": 1}
}
EOF
    TBASE="http://127.0.0.1:$PORT_BAN"
    "$BIN" "$TDIR/config.json" >"$TDIR/run.log" 2>&1 &
    TPID=$!
    READY=0
    i=0
    while [ "$i" -lt 40 ]; do
      if curl -s -m 1 -o /dev/null "$TBASE/health" 2>/dev/null; then READY=1; break; fi
      sleep 0.25
      i=$((i + 1))
    done

    if [ "$READY" != "1" ]; then
      no B13_ban "临时实例没起来（见 $TDIR/run.log）"
      kill "$TPID" 2>/dev/null
      rm -rf "$TDIR"
    else
      BPASS='Smoke-Pass-2026'
      BADIP='203.0.113.9'
      # 新装默认账号 admin/admin，先登录才能改配置
      BANJAR="$TDIR/admin.jar"
      curl -s -m "$CURL_TIMEOUT" -c "$BANJAR" -o /dev/null \
        --data-urlencode "user=admin" --data-urlencode "pass=admin" "$TBASE/login" 2>/dev/null
      # 登录配置交给服务端算哈希，脚本不碰 PBKDF2
      curl -s -m "$CURL_TIMEOUT" -b "$BANJAR" -o /dev/null -X POST -H 'Content-Type: application/json' \
        -d "{\"login_user\":\"smoke\",\"login_pass\":\"$BPASS\",\"trust_proxy\":true,\"session_days\":1}" \
        "$TBASE/api/config" 2>/dev/null
      sleep 0.3

      codes=""
      for k in 1 2 3 4 5; do
        c=$(curl -s -m "$CURL_TIMEOUT" -o /dev/null -w '%{http_code}' \
          -H "X-Forwarded-For: $BADIP" \
          --data-urlencode "user=smoke" --data-urlencode "pass=wrong-$k" "$TBASE/login" 2>/dev/null)
        codes="$codes $c"
      done
      # 第 6 次：密码正确，但应当已经被封禁
      c6=$(curl -s -m "$CURL_TIMEOUT" -o /dev/null -w '%{http_code}' \
        -H "X-Forwarded-For: $BADIP" \
        --data-urlencode "user=smoke" --data-urlencode "pass=$BPASS" "$TBASE/login" 2>/dev/null)
      # 内网（不带代理头）不受影响
      cl=$(curl -s -m "$CURL_TIMEOUT" -o /dev/null -w '%{http_code}' -c "$TDIR/jar" \
        --data-urlencode "user=smoke" --data-urlencode "pass=$BPASS" "$TBASE/login" 2>/dev/null)
      # 从内网会话手动解封
      cub=$(curl -s -m "$CURL_TIMEOUT" -b "$TDIR/jar" -X POST -H 'Content-Type: application/json' \
        -d "{\"ip\":\"$BADIP\"}" "$TBASE/api/security/unban" 2>/dev/null)
      # 解封后同一公网 IP 应能重新登录
      c7=$(curl -s -m "$CURL_TIMEOUT" -o /dev/null -w '%{http_code}' \
        -H "X-Forwarded-For: $BADIP" \
        --data-urlencode "user=smoke" --data-urlencode "pass=$BPASS" "$TBASE/login" 2>/dev/null)
      banfile=0
      [ -s "$TDIR/bans.json" ] && banfile=1

      if [ "$codes" = " 401 401 401 401 403" ] && [ "$c6" = "403" ] \
         && [ "$cl" = "302" ] && [ "$c7" = "302" ] && [ "$banfile" = "1" ] \
         && printf '%s' "$cub" | grep -q '"ok":true'; then
        ok B13_ban "5 次失败即封禁 / 内网免疫 / 解封恢复 / 已落盘"
      else
        no B13_ban "序列[$codes] 第6次=$c6 内网=$cl 解封后=$c7 bans.json=$banfile unban=$cub"
      fi

      kill "$TPID" 2>/dev/null
      wait "$TPID" 2>/dev/null
      rm -rf "$TDIR"
    fi
  fi
fi

# ---------- B14 本地目录树只保留 2 棵 ----------
TREE_DIR="${TREE_DIR:-/data/app/gateway/tree}"
if [ -d "$TREE_DIR" ]; then
  n=$(find "$TREE_DIR" -maxdepth 1 -name 'tree-*.txt' 2>/dev/null | wc -l)
  if [ "$n" -le 2 ]; then ok B14_tree_keep "本地目录树 $n 棵（≤2）"
  else no B14_tree_keep "目录树 $n 棵，超过 2"; fi
else
  echo "  SKIP  B14_tree_keep                  还没有目录树"
fi

# ---------- B15 进度字段 ----------
body=$(get "$BASE/api/status")
if printf '%s' "$body" | grep -q '"progress_pct"'; then
  ok B15_progress_field "有 progress_pct"
else
  no B15_progress_field "缺 progress_pct"
fi

# ---------- B16 增量水位 ----------
WM="${WM_FILE:-/data/app/gateway/life-watermark.json}"
if [ -f "$WM" ]; then ok B16_watermark "水位文件存在"
else echo "  SKIP  B16_watermark                  还没有跑过增量"; fi

# ---------- B17 /p 路由（不存在的 hash 应为 404） ----------
c=$(code "$BASE/p/ffffffffffff.mkv")
if [ "$c" = "404" ]; then ok B17_path_route "未知 hash → 404"
else no B17_path_route "期望 404，实际 $c"; fi

# ---------- 汇总 ----------
echo
echo "--------------------------------------------"
echo "  通过 $PASS / $((PASS + FAIL))"
[ "$SKIP" -gt 0 ] && echo "  跳过 $SKIP 项：${SKIPPED[*]}"
if [ "$FAIL" -gt 0 ]; then
  echo "  失败项：${FAILED[*]}"
  echo "  结论：❌ 不通过"
  exit 1
fi
echo "  结论：✅ 全部通过"
exit 0

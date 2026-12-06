#!/usr/bin/env bash
# 冒烟测试：v2.0 基线验收 S0（B01–B10）
#
# 用法（在 NAS 上执行）：
#   bash scripts/smoke.sh
#   BASE=http://127.0.0.1:9527 PROXY=http://127.0.0.1:18096 bash scripts/smoke.sh
#
# 可选环境变量：
#   SMOKE_USER / SMOKE_PASS   管理面板开了 BasicAuth 时需要
#   PICKCODE                  指定一个 pickcode（默认从 /data/strm 里第一个 .strm 自动取）
#   STRM_DIR                  默认 /data/strm
#
# 退出码：0 = 全部通过，1 = 有失败

BASE="${BASE:-http://127.0.0.1:9527}"
PROXY="${PROXY:-http://127.0.0.1:18096}"
STRM_DIR="${STRM_DIR:-/data/strm}"
CURL_TIMEOUT="${CURL_TIMEOUT:-10}"

AUTH=()
if [ -n "${SMOKE_USER:-}" ]; then
  AUTH=(-u "${SMOKE_USER}:${SMOKE_PASS:-}")
fi

PASS=0
FAIL=0
FAILED=()

ok() { PASS=$((PASS + 1)); printf "  PASS  %-30s %s\n" "$1" "${2:-}"; }
no() { FAIL=$((FAIL + 1)); FAILED+=("$1"); printf "  FAIL  %-30s %s\n" "$1" "${2:-}"; }

code() { curl -s -m "$CURL_TIMEOUT" -o /dev/null -w '%{http_code}' "${AUTH[@]}" "$1" 2>/dev/null; }

echo "冒烟测试  $(date '+%Y-%m-%d %H:%M:%S')"
echo "  BASE=$BASE"
echo "  PROXY=$PROXY"
echo

# ---------- B01 ----------
c=$(code "$BASE/health")
[ "$c" = "200" ] && ok B01_health 200 || no B01_health "HTTP $c"

# ---------- B02 ----------
body=$(curl -s -m "$CURL_TIMEOUT" "${AUTH[@]}" "$BASE/api/config" 2>/dev/null)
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
body=$(curl -s -m "$CURL_TIMEOUT" "${AUTH[@]}" "$BASE/api/status" 2>/dev/null)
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
body=$(curl -s -m "$CURL_TIMEOUT" "${AUTH[@]}" "$BASE/manual.html" 2>/dev/null)
ver=$(printf '%s' "$body" | grep -o '版本 v[0-9][0-9A-Za-z.-]*' | head -1)
[ -n "$ver" ] && ok B04_manual "$ver" || no B04_manual "无版本号"

# ---------- 取一个 pickcode ----------
PC="${PICKCODE:-}"
if [ -z "$PC" ]; then
  f=$(find "$STRM_DIR" -maxdepth 4 -name '*.strm' -print -quit 2>/dev/null)
  if [ -n "$f" ]; then
    content=$(head -c 512 "$f" 2>/dev/null)
    PC=$(printf '%s' "$content" | sed -n 's#.*/[a-z]*/\([A-Za-z0-9]\{6,\}\)\.[A-Za-z0-9]\{2,4\}.*#\1#p' | head -1)
  fi
fi

if [ -z "$PC" ]; then
  no B05_play_302 "找不到 pickcode（可用 PICKCODE=xxx 指定）"
  no B06_stream_1mb "同上"
else
  # ---------- B05 ----------
  out=$(curl -s -m "$CURL_TIMEOUT" -o /dev/null -w '%{http_code}|%{redirect_url}' "${AUTH[@]}" "$BASE/play/$PC.mkv" 2>/dev/null)
  hc=${out%%|*}
  loc=${out#*|}
  if [ "$hc" = "302" ] && printf '%s' "$loc" | grep -q '115cdn.net'; then
    ok B05_play_302 "302 → $(printf '%s' "$loc" | cut -d/ -f3)"
  else
    no B05_play_302 "HTTP $hc loc=${loc:0:60}"
  fi

  # ---------- B06 中转模式已下线（/stream 必须 404） ----------
if [ -z "$PC" ]; then
  no B06_stream_removed "找不到 pickcode"
else
  c=$(code "$BASE/stream/$PC.mkv")
  if [ "$c" = "404" ]; then
    ok B06_stream_removed "已下线（404）"
  else
    no B06_stream_removed "期望 404，实际 $c"
  fi
fi
fi
# ---------- B07 ----------
c=$(code "$PROXY/localplayer.js")
[ "$c" = "200" ] && ok B07_proxy_localplayer 200 || no B07_proxy_localplayer "HTTP $c"

# ---------- B08 ----------
# Emby 根路径通常 302 到 web/index.html，跟随跳转后看最终状态
c=$(curl -sL -m "$CURL_TIMEOUT" -o /dev/null -w '%{http_code}' "${AUTH[@]}" "$PROXY/" 2>/dev/null)
[ "$c" = "200" ] && ok B08_proxy_root "跟随后 200" || no B08_proxy_root "HTTP $c"

# ---------- B09 配置保存后回读一致（写回相同值，不改配置） ----------
cur=$(curl -s -m "$CURL_TIMEOUT" "${AUTH[@]}" "$BASE/api/config" 2>/dev/null |
  python3 -c 'import json,sys;d=json.load(sys.stdin);print("true" if d.get("prune") else "false")' 2>/dev/null)
if [ -z "$cur" ]; then
  no B09_config_roundtrip "读不到 prune"
else
  curl -s -m "$CURL_TIMEOUT" "${AUTH[@]}" -X POST -H 'Content-Type: application/json' \
    -d "{\"prune\":$cur}" "$BASE/api/config" >/dev/null 2>&1
  back=$(curl -s -m "$CURL_TIMEOUT" "${AUTH[@]}" "$BASE/api/config" 2>/dev/null |
    python3 -c 'import json,sys;d=json.load(sys.stdin);print("true" if d.get("prune") else "false")' 2>/dev/null)
  [ "$cur" = "$back" ] && ok B09_config_roundtrip "prune=$cur 回读一致" || no B09_config_roundtrip "写入 $cur 回读 $back"
fi

# ---------- B10 ----------
body=$(curl -s -m "$CURL_TIMEOUT" "${AUTH[@]}" "$BASE/api/logs/days" 2>/dev/null)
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
body=$(curl -s -m 40 "${AUTH[@]}" "$BASE/api/selftest/play" 2>/dev/null)
if printf '%s' "$body" | python3 -c '
import json,sys
d=json.load(sys.stdin)
sys.exit(0 if d.get("ok") and len(d.get("steps") or []) >= 3 else 1)
' 2>/dev/null; then
  ok B11_selftest "$(printf '%s' "$body" | python3 -c 'import json,sys;d=json.load(sys.stdin);print(len(d["steps"]))') 步全通"
else
  no B11_selftest "$(printf '%s' "$body" | head -c 120)"
fi
# ---------- 汇总 ----------
echo
echo "--------------------------------------------"
echo "  通过 $PASS / $((PASS + FAIL))"
if [ "$FAIL" -gt 0 ]; then
  echo "  失败项：${FAILED[*]}"
  echo "  结论：❌ 不通过"
  exit 1
fi
echo "  结论：✅ 全部通过"
exit 0

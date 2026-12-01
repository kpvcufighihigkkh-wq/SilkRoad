#!/bin/bash
# IGH Center Server API 冒烟测试
#
# 为什么是「只读」冒烟：Center 是数据汇聚端，lot/bobbin/barrel 等写接口只在
# Edge 侧。对 Center 发 POST 造数等于让只读端承担写语义，跑一次就污染一次库，
# 而且接口本身并不存在 —— 旧脚本正是因此得到「失败」却与真实服务无关的结论。
# 这里验证的是现场最关心的一条链：能登录，登录后各只读视图都能取到合法响应。

set -euo pipefail

# 默认指向中心端代码默认端口（cmd/center-server/main.go）；现场可用环境变量覆盖。
BASE_URL="${BASE_URL:-http://localhost:8201}"

GREEN='\033[0;32m'
RED='\033[0;31m'
YELLOW='\033[1;33m'
NC='\033[0m' # No Color

# fail 打印响应体并非零退出：只报「失败」时现场无法判断是 401、404 还是空库，
# 必须把原始响应打出来才能定位。
fail() {
    local reason="$1" body="${2:-}"
    echo -e "${RED}✗ 失败${NC}" >&2
    echo "$reason" >&2
    if [[ -n "$body" ]]; then
        echo "响应体:" >&2
        printf '%s\n' "$body" >&2
    fi
    exit 1
}

# http_get PATH TOKEN 输出「响应体 + 最后一行 HTTP 状态码」。
# 不依赖 jq：现场机器上不一定装，grep 足够判断 code 字段。
#
# curl 失败（连不上、DNS 错）时它没有任何响应体可打印，而 set -e 会让
# 赋值语句静默退出 —— 现场最常见的错就是端口不对，因此这里显式兜住，
# 给出「哪个地址连不上」而不是一个空白的非零退出。
http_get() {
    local path="$1" token="${2:-}" out rc
    local curl_args=(-sS -X GET -w '\n%{http_code}')
    if [[ -n "$token" ]]; then
        curl_args+=(-H "Authorization: Bearer $token")
    fi
    if out=$(curl "${curl_args[@]}" "$BASE_URL$path"); then
        printf '%s' "$out"
        return 0
    else
        rc=$?
        fail "GET $path 请求失败（curl 退出码 $rc），请确认 $BASE_URL 上的 Center 正在运行" ""
    fi
}

echo "=========================================="
echo "IGH Center Server API 冒烟测试"
echo "目标: $BASE_URL"
echo "=========================================="

# 1. 健康检查
# 判据是 HTTP 200 + status=ok，而不是 grep "code":0 —— /health 的重点是
# 「能提供服务」（服务端会真查一次库），只看统一响应壳里的 code 无法区分
# 数据库不可用的 503。
echo -e "\n${YELLOW}[TEST 1]${NC} 健康检查"
HEALTH_RAW=$(http_get "/health")
HEALTH_CODE=$(printf '%s\n' "$HEALTH_RAW" | tail -n1)
HEALTH_BODY=$(printf '%s\n' "$HEALTH_RAW" | sed '$d')

if [[ "$HEALTH_CODE" != "200" ]]; then
    fail "GET /health 期望 HTTP 200，实际 $HEALTH_CODE" "$HEALTH_BODY"
fi
if ! grep -q '"status":"ok"' <<<"$HEALTH_BODY"; then
    fail 'GET /health 返回 200 但 status 不是 "ok"' "$HEALTH_BODY"
fi
echo -e "${GREEN}✓ 通过${NC}"

# 2. 登录获取 Token
echo -e "\n${YELLOW}[TEST 2]${NC} 管理员登录 (POST /v1/login)"
LOGIN_RAW=$(curl -sS -X POST -w '\n%{http_code}' "$BASE_URL/v1/login" \
    -H "Content-Type: application/json" \
    -d '{"username":"admin","password":"admin123"}') || fail \
    "POST /v1/login 请求失败（curl 退出码 $?），请确认 $BASE_URL 上的 Center 正在运行" ""
LOGIN_CODE=$(printf '%s\n' "$LOGIN_RAW" | tail -n1)
LOGIN_BODY=$(printf '%s\n' "$LOGIN_RAW" | sed '$d')

if [[ "$LOGIN_CODE" != "200" ]]; then
    fail "POST /v1/login 期望 HTTP 200，实际 $LOGIN_CODE" "$LOGIN_BODY"
fi
TOKEN=$(grep -o '"token":"[^"]*"' <<<"$LOGIN_BODY" | head -n1 | cut -d'"' -f4 || true)
if [[ -z "$TOKEN" ]]; then
    fail "登录响应里没有 token" "$LOGIN_BODY"
fi
echo -e "${GREEN}✓ 通过${NC}"

# 3. 只读端点逐个校验
# 全部走 GET；列表类只要求统一响应壳 code=0，不假定库里有数据 —— 空库时
# data 为空数组同样是「服务正常」，脚本不替现场编造数据。
ENDPOINTS=(
    "/v1/users/me"
    "/v1/lots"
    "/v1/bobbins?page_size=1"
    "/v1/barrels"
    "/v1/pallets"
    "/v1/cartons"
    "/v1/reports/production-overview"
    "/v1/edges"
)

idx=3
for path in "${ENDPOINTS[@]}"; do
    echo -e "\n${YELLOW}[TEST $idx]${NC} GET $path"
    RAW=$(http_get "$path" "$TOKEN")
    HTTP_CODE=$(printf '%s\n' "$RAW" | tail -n1)
    BODY=$(printf '%s\n' "$RAW" | sed '$d')

    if [[ "$HTTP_CODE" != "200" ]]; then
        fail "GET $path 期望 HTTP 200，实际 $HTTP_CODE" "$BODY"
    fi
    if ! grep -q '"code":0' <<<"$BODY"; then
        fail "GET $path 返回 200 但 code 不为 0" "$BODY"
    fi
    echo -e "${GREEN}✓ 通过${NC}"
    idx=$((idx + 1))
done

echo -e "\n=========================================="
echo -e "${GREEN}全部测试通过${NC}"
echo "=========================================="

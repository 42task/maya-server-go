#!/usr/bin/env bash
# Exercise the Go image and disposable backing services.
set -euo pipefail
cd "$(dirname "$0")/../.."
sandbox=$(mktemp -d)
project="maya-go-test-$(openssl rand -hex 6)"
export WECHAT_APP_ID=wx1111111111111111 WECHAT_APP_SECRET=local-smoke-only
export ROOT_PHONE='' ADMIN_LOGIN_ENV_VERSION=develop ROKID_DEVELOPER_SK=''
export DEVICE_SIGNING_SECRET='' DEVICE_SIGNING_REQUIRED=true
export AVATAR_COS_BUCKET='' AVATAR_COS_REGION='' AVATAR_COS_ROLE_NAME=''
export MYSQL_DATABASE=leqi_test MYSQL_USER=leqi_test
export MYSQL_PASSWORD=$(openssl rand -hex 16)
export MYSQL_ROOT_PASSWORD=$(openssl rand -hex 16)
export API_PORT=0 PUBLIC_ORIGIN=http://127.0.0.1
cat > "$sandbox/override.yml" <<'YML'
services:
  api:
    platform: linux/amd64
    mem_limit: 256m
    healthcheck:
      test: ["CMD", "/maya-api", "-healthcheck"]
      interval: 2s
      retries: 20
YML
compose=(docker compose --env-file /dev/null -p "$project" -f compose.yml -f "$sandbox/override.yml")
cleanup() {
  "${compose[@]}" down --volumes --rmi local >/dev/null
  rm -f "$sandbox/override.yml"
  rmdir "$sandbox"
}
trap cleanup EXIT
"${compose[@]}" up -d --build --wait --wait-timeout 150
origin="http://$("${compose[@]}" port api 8080)"
curl -fsS "$origin/health" | grep -F '"ok":true'
curl -fsS "$origin/api/v1/games" | grep -F 'leqi-manufacturing'
curl -fsS "$origin/bind" | grep -F '扫码绑定'
test "$(curl -sS -o /dev/null -w '%{http_code}' "$origin/")" = 404
curl -fsS "$origin/api/v1/leaderboard" | grep -F '"items":[]'
test "$(curl -sS -o /dev/null -w '%{http_code}' "$origin/api/v1/me")" = 401
"${compose[@]}" restart api
origin="http://$("${compose[@]}" port api 8080)"
curl --retry 12 --retry-delay 1 --retry-all-errors -fsS "$origin/health" | grep -F '"ok":true'
echo "Go API, MySQL and Redis passed."

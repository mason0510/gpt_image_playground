#!/usr/bin/env bash
# 将当前已提交的 gpt_image_playground 前后端发布到 studio1.tap365.org。
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
REMOTE="${SPACE_PROD_REMOTE:-ubuntu@192.99.71.43}"
SITE="${SPACE_PROD_SITE:-https://studio1.tap365.org}"
TS="${1:-$(date +%Y%m%d_%H%M%S)}"
TASK="$ROOT/.codex/tasks/${TS}-space-production-deploy"
WORK="/tmp/space-production-${TS}"
ARCHIVE="/tmp/space-production-${TS}.tgz"
REMOTE_ARCHIVE="/tmp/$(basename "$ARCHIVE")"
KEY_FILE="/Users/houzi/.codex/secrets/kay.env"

fail() { echo "发布失败: $*" >&2; exit 1; }
key_value() { awk -F= -v name="$1" '$1==name {print substr($0,index($0,"=")+1); exit}' "$KEY_FILE"; }
fingerprint() { local value="$1"; printf 'len=%d suffix=%s sha256=%s\n' "${#value}" "${value: -4}" "$(printf %s "$value" | shasum -a 256 | awk '{print $1}')"; }

cd "$ROOT"
git diff --quiet -- public/sw.js server/limited-free-proxy/main.go server/limited-free-proxy/main_test.go || fail "待发布源码存在未提交修改"
test -r "$KEY_FILE" || fail "未找到安全 Key 文件"
GROK_KEY="$(key_value GROK_IMAGE_API_KEY)"
GPT_KEY="$(key_value SUBLB_IMAGE_API_KEY)"
GPT_BASE_URL="${SPACE_GPT_UPSTREAM_BASE_URL:-https://sub-lb.tap365.org}"
test -n "$GROK_KEY" && test -n "$GPT_KEY" || fail "安全 Key 文件缺少所需字段"
test "${GPT_KEY: -4}" = "7621" || fail "GPT Key 指纹不匹配"

mkdir -p "$TASK" "$WORK/public" "$WORK/evidence"
{
  echo "task_id=$TS"
  echo "commit=$(git rev-parse HEAD)"
  echo "site=$SITE"
  echo "grok_key=$(fingerprint "$GROK_KEY")"
  echo "gpt_key=$(fingerprint "$GPT_KEY")"
} > "$TASK/preflight.txt"

ssh -o BatchMode=yes -o ConnectTimeout=10 "$REMOTE" 'sudo -n true && systemctl is-active --quiet imagination-space-api-proxy.service && systemctl is-active --quiet caddy.service' || fail "远端权限或服务 preflight 未通过"

printf '[1/3] 构建\n'
(cd server/limited-free-proxy && go vet ./...) | tee "$TASK/go-vet.log"
npm run build | tee "$TASK/npm-build.log"
(cd server/limited-free-proxy && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags='-s -w' -o "$WORK/imagination-space-api-proxy" .)
file "$WORK/imagination-space-api-proxy" | tee "$TASK/backend-file.log"
test -f dist/index.html
cp -a dist/. "$WORK/public/"
cp public/sw.js "$WORK/public/sw.js"
SW_CACHE="$(sed -n "s/.*'\(gpt-image-playground-v[^']*\)'.*/\1/p" public/sw.js | head -1)"
test "$SW_CACHE" = 'gpt-image-playground-v0.1.55' || fail "Service Worker 版本不符"
ASSET="$(basename "$(find dist/assets -maxdepth 1 -name 'index-*.js' -type f | sort | tail -1)")"
printf 'commit=%s\nsw_cache=%s\nasset=%s\n' "$(git rev-parse HEAD)" "$SW_CACHE" "$ASSET" > "$WORK/evidence/manifest.txt"
(cd "$WORK" && tar -czf "$ARCHIVE" .)
shasum -a 256 "$ARCHIVE" | tee "$TASK/artifact.sha256"

printf '[2/3] 上传、备份、切换\n'
scp "$ARCHIVE" "$REMOTE:$REMOTE_ARCHIVE" | tee "$TASK/upload.log"
printf %s "$GPT_KEY" | ssh "$REMOTE" "sudo -n install -m 600 /dev/stdin /tmp/space-gpt-key-$TS"
ssh "$REMOTE" "sudo -n bash -s" -- "$TS" "$REMOTE_ARCHIVE" "$GPT_BASE_URL" <<'REMOTE_SCRIPT' | tee "$TASK/remote-deploy.log"
set -euo pipefail
TS="$1"
ARCHIVE="$2"
GPT_BASE_URL="$3"
BASE=/srv/gpt_image_playground
RELEASE="$BASE/releases/$TS"
PUBLIC=/srv/www/studio1/public
BIN=/usr/local/bin/imagination-space-api-proxy
ENV=/etc/imagination-space-api-proxy.env
BACKUP="$BASE/backups/$TS"
KEY="/tmp/space-gpt-key-$TS"
mkdir -p "$RELEASE" "$BACKUP" /srv/deploy-evidence
tar -xzf "$ARCHIVE" -C "$RELEASE"
tar -czf "$BACKUP/studio1-public-before.tgz" -C "$PUBLIC" .
cp -a "$BIN" "$BACKUP/imagination-space-api-proxy.before"
cp -a "$ENV" "$BACKUP/imagination-space-api-proxy.env.before"
key="$(cat "$KEY")"
rm -f "$KEY"
awk -F= -v key="$key" -v base="$GPT_BASE_URL" 'BEGIN{keyFound=0; baseFound=0} $1=="IMAGINATION_SPACE_GPT_FALLBACK_API_KEY" {$0=$1"="key; keyFound++} $1=="IMAGINATION_SPACE_GPT_FALLBACK_BASE_URL" {$0=$1"="base; baseFound++} {print} END {if(keyFound>1 || baseFound>1) exit 42; if(!keyFound) print "IMAGINATION_SPACE_GPT_FALLBACK_API_KEY="key; if(!baseFound) print "IMAGINATION_SPACE_GPT_FALLBACK_BASE_URL="base}' "$ENV" > "$ENV.next"
install -m 600 "$ENV.next" "$ENV"
rm -f "$ENV.next"
rsync -a --delete "$RELEASE/public/" "$PUBLIC/"
install -m 0755 "$RELEASE/imagination-space-api-proxy" "$BIN"
systemctl restart imagination-space-api-proxy.service
sleep 2
systemctl is-active --quiet imagination-space-api-proxy.service
systemctl is-active --quiet caddy.service
cp -a "$RELEASE/evidence" "/srv/deploy-evidence/space-$TS"
echo "backup=$BACKUP"
echo "release=$RELEASE"
REMOTE_SCRIPT

printf '[3/3] 线上产物回读\n'
postman collection run docs/space.tap365.org.postman_collection.json -i Models/GET\ /v1/models --env-var "base_url=$SITE/api-proxy" --env-var 'api_key=__IMAGINATION_SPACE_LIMITED_FREE_KEY__' --env-var "device_fingerprint=release-$TS" -r cli,json --reporter-json-export "$TASK/models-postman.json" --reporter-json-omitAllHeadersAndBody | tee "$TASK/models-postman.cli.txt"
ssh "$REMOTE" "sudo -n awk -F= '\''/^(IMAGINATION_SPACE_LIMITED_FREE_API_KEY|IMAGINATION_SPACE_GPT_FALLBACK_API_KEY)=/{printf \"%s len=%d suffix=%s\\n\",\$1,length(\$2),substr(\$2,length(\$2)-3)}'\'' /etc/imagination-space-api-proxy.env; journalctl -u imagination-space-api-proxy.service -n 30 --no-pager" | tee "$TASK/remote-readback.log"
printf 'DONE task=%s site=%s sw=%s\n' "$TASK" "$SITE" "$SW_CACHE"

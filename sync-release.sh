#!/usr/bin/env bash
# 发布镜像：把源仓库最近一次发布的 Release 推送到目标仓库，并设为目标仓库的最新发布（latest）。
#
# 复制内容：标题、说明正文、全部附件、pre-release 标记。目标仓库已有同名 tag 时更新该
# Release 并覆盖同名附件，可反复执行（幂等）；没有该 tag 时由 GitHub 用 --target 指定的
# 分支/提交新建 tag——两个仓库历史无关，tag 只代表打包版本号，不对应目标仓库里的源码提交。
#
# 依赖：bash + curl + python（python3 / python / py -3 任一）；不需要 gh。
# 认证：GH_TOKEN 或 GITHUB_TOKEN。私有源仓库必须靠它读；写目标仓库也必须带。
#       Actions 自带的 GITHUB_TOKEN 只能写本仓库，跨仓库要换成同时能访问两个仓库的 PAT。
# 代理：默认走本地代理 http://127.0.0.1:1088；--proxy 换地址，--no-proxy 直连。
set -euo pipefail

SRC_REPO="${SRC_REPO:-litai686/TigerAgent}"
DST_REPO="${DST_REPO:-litai686/tiger}"
DST_REF="${DST_REF:-}"
TAG=""
DRY_RUN=0
ADD_FOOTER=1
API_BASE="${GITHUB_API_URL:-https://api.github.com}"
UPLOAD_BASE="${GITHUB_UPLOADS_URL:-https://uploads.github.com}"
PROXY="${PROXY:-http://127.0.0.1:1088}"

usage() {
  cat <<'EOF'
发布镜像：把源仓库最近一次发布的 Release 推送到目标仓库，并设为目标仓库的最新发布。

用法:
  ./sync-release.sh [选项]

选项:
  --tag <tag>        指定源仓库的 Release 标签（默认取最近一次已发布的 Release）
  --src-repo <o/r>   源仓库，默认 litai686/TigerAgent
  --dst-repo <o/r>   目标仓库，默认 litai686/tiger
  --target <ref>     目标仓库新建 tag 时指向的分支/提交，默认目标仓库的默认分支
  --proxy <url>      走指定代理，默认 http://127.0.0.1:1088
  --no-proxy         直连，不走代理
  --no-footer        说明正文末尾不追加「镜像自哪里」的来源行
  --dry-run          只读取两个仓库并打印计划，不写入目标仓库
  -h, --help         显示本帮助

环境变量:
  GH_TOKEN / GITHUB_TOKEN   GitHub 令牌；不设时自动取 gh 登录态，再取 git 凭据管理器
                            里存过的 GitHub HTTPS 令牌（SSH key 不能调 API，必须 HTTP 令牌）
  SRC_REPO、DST_REPO、DST_REF   同上面的 --src-repo / --dst-repo / --target
  PROXY                        代理地址，同 --proxy（默认 http://127.0.0.1:1088）；直连用 --no-proxy

例:
  GH_TOKEN=ghp_xxx ./sync-release.sh
  GH_TOKEN=ghp_xxx ./sync-release.sh --tag v0.6.4 --dry-run
EOF
}

log() { printf '%s\n' "$*"; }
die() { printf '错误: %s\n' "$*" >&2; exit 1; }
# brief <文件>：把 GitHub 返回的 JSON 压成一行，错误信息里只带一行上下文
brief() { tr -d '\r\n' < "$1" | head -c 200; }

while [ $# -gt 0 ]; do
  case "$1" in
    --tag) TAG="${2:-}"; shift 2 ;;
    --tag=*) TAG="${1#*=}"; shift ;;
    --src-repo) SRC_REPO="${2:-}"; shift 2 ;;
    --src-repo=*) SRC_REPO="${1#*=}"; shift ;;
    --dst-repo) DST_REPO="${2:-}"; shift 2 ;;
    --dst-repo=*) DST_REPO="${1#*=}"; shift ;;
    --target) DST_REF="${2:-}"; shift 2 ;;
    --target=*) DST_REF="${1#*=}"; shift ;;
    --proxy) PROXY="${2:-}"; shift 2 ;;
    --proxy=*) PROXY="${1#*=}"; shift ;;
    --no-proxy) PROXY=""; shift ;;
    --no-footer) ADD_FOOTER=0; shift ;;
    --dry-run) DRY_RUN=1; shift ;;
    -h|--help) usage; exit 0 ;;
    *) die "未知参数: $1（--help 查看用法）" ;;
  esac
done

command -v curl >/dev/null 2>&1 || die "缺少 curl"

# 网络错误提示里带出代理，代理没开时一眼看出该加 --no-proxy
if [ -n "$PROXY" ]; then
  PROXY_HINT="（当前走代理 $PROXY；代理不可用请加 --no-proxy 或换 --proxy 地址）"
else
  PROXY_HINT=""
fi

# 逐个验证能真正跑起来：Windows 上 python3 可能只是应用商店的占位程序
PY=""
for cand in python3 python; do
  if command -v "$cand" >/dev/null 2>&1 && "$cand" -c 'import json' >/dev/null 2>&1; then
    PY="$cand"
    break
  fi
done
if [ -z "$PY" ] && command -v py >/dev/null 2>&1 && py -3 -c 'import json' >/dev/null 2>&1; then
  PY="py -3"
fi
[ -n "$PY" ] || die "缺少可用的 python3 / python（只用来解析 JSON）"

# 令牌来源（先到先用，本机已登录就不用再配）：
#   1. GH_TOKEN / GITHUB_TOKEN 环境变量
#   2. gh CLI 的登录态（gh auth token）
#   3. git 凭据管理器里存过的 GitHub HTTPS 令牌（Git Credential Manager 存的就是 OAuth/PAT）
#   4. 明文 ~/.git-credentials 里的 github.com 条目（credential.helper=store 时）
# SSH key 只够 git push，调 Releases API 必须用 HTTP 令牌，所以第 3、4 步只认 HTTPS 凭据。
TOKEN=""
TOKEN_SOURCE=""
if [ -n "${GH_TOKEN:-}" ]; then
  TOKEN="$GH_TOKEN"
  TOKEN_SOURCE="GH_TOKEN 环境变量"
elif [ -n "${GITHUB_TOKEN:-}" ]; then
  TOKEN="$GITHUB_TOKEN"
  TOKEN_SOURCE="GITHUB_TOKEN 环境变量"
elif command -v gh >/dev/null 2>&1 \
  && TOKEN="$(gh auth token 2>/dev/null || true)" && [ -n "$TOKEN" ]; then
  TOKEN_SOURCE="gh auth token"
elif command -v git >/dev/null 2>&1 \
  && TOKEN="$(printf 'protocol=https\nhost=github.com\n\n' \
    | GIT_TERMINAL_PROMPT=0 GCM_INTERACTIVE=never git credential fill 2>/dev/null \
    | tr -d '\r' | sed -n 's/^password=//p' | head -n 1)" && [ -n "$TOKEN" ]; then
  TOKEN_SOURCE="git 凭据管理器"
elif [ -f "${HOME:-/nonexistent}/.git-credentials" ] \
  && TOKEN="$(tr -d '\r' < "$HOME/.git-credentials" \
    | sed -n 's#^https://[^:]*:\([^@]*\)@github\.com$#\1#p' | head -n 1)" && [ -n "$TOKEN" ]; then
  TOKEN_SOURCE="~/.git-credentials"
fi

AUTH_HINT=""
if [ -z "$TOKEN" ]; then
  AUTH_HINT="（需要 HTTP 令牌：GH_TOKEN=xxx，或先 gh auth login / 用 HTTPS 登录过 GitHub）"
  log "提示: 没找到 GitHub 令牌（已试 GH_TOKEN/GITHUB_TOKEN、gh auth token、git 凭据管理器、~/.git-credentials）"
  log "      此时只能读公开仓库；GitHub 对无权访问的私有仓库一律回 404，所以私有源仓库会「看不见」"
else
  log "令牌来源: $TOKEN_SOURCE"
fi

ORIG_PWD="$(pwd)"
WORKDIR="$(mktemp -d "${TMPDIR:-/tmp}/sync-release.XXXXXX")"
cleanup() {
  cd "$ORIG_PWD" 2>/dev/null || cd /
  rm -rf "$WORKDIR"
}
trap cleanup EXIT
# 后续一律使用相对路径：Windows 上 bash 的临时目录路径原生 curl/python 解析不了
cd "$WORKDIR"

cat > json_helper.py <<'PY'
import json
import os
import sys
import urllib.parse

try:
    sys.stdout.reconfigure(encoding="utf-8", errors="replace")
except AttributeError:
    pass


def read(path):
    with open(path, encoding="utf-8") as fh:
        return json.load(fh)


def write(path, text):
    with open(path, "w", encoding="utf-8", newline="\n") as fh:
        fh.write(text)


def cmd_meta(src, out):
    rel = read(src)
    os.makedirs(out, exist_ok=True)
    write(os.path.join(out, "tag"), rel.get("tag_name") or "")
    write(os.path.join(out, "name"), rel.get("name") or rel.get("tag_name") or "")
    write(os.path.join(out, "prerelease"), "1" if rel.get("prerelease") else "0")
    write(os.path.join(out, "id"), str(rel.get("id") or ""))
    write(os.path.join(out, "html_url"), rel.get("html_url") or "")
    write(os.path.join(out, "body.md"), rel.get("body") or "")
    rows = []
    for asset in rel.get("assets") or []:
        rows.append("\t".join([
            str(asset.get("id") or ""),
            asset.get("name") or "",
            str(asset.get("size") or 0),
            asset.get("url") or "",
        ]))
    write(os.path.join(out, "assets.tsv"), "".join(row + "\n" for row in rows))


def cmd_pick(list_path, out):
    for rel in read(list_path):
        if rel.get("draft"):
            continue
        write(out, json.dumps(rel, ensure_ascii=False))
        return
    sys.exit(3)


def cmd_field(src, key):
    value = read(src)
    for part in key.split("."):
        if isinstance(value, dict):
            value = value.get(part)
        elif isinstance(value, list):
            value = value[int(part)]
        else:
            value = None
        if value is None:
            break
    if value is None:
        sys.stdout.write("\n")
    elif isinstance(value, bool):
        sys.stdout.write("true\n" if value else "false\n")
    else:
        sys.stdout.write("%s\n" % value)


def cmd_assets(src):
    for asset in read(src).get("assets") or []:
        sys.stdout.write("%s\t%s\n" % (asset.get("id") or "", asset.get("name") or ""))


def cmd_payload(kind, out, tag, target, name, prerelease, body_path):
    with open(body_path, encoding="utf-8") as fh:
        body = fh.read()
    data = {
        "name": name,
        "body": body,
        "draft": False,
        "prerelease": prerelease == "1",
    }
    if kind == "create":
        data["tag_name"] = tag
        if target:
            data["target_commitish"] = target
    if prerelease != "1":
        data["make_latest"] = "true"
    with open(out, "w", encoding="utf-8", newline="\n") as fh:
        json.dump(data, fh, ensure_ascii=False)


def main(argv):
    if len(argv) < 2:
        sys.exit(2)
    cmd = argv[1]
    if cmd == "meta":
        cmd_meta(argv[2], argv[3])
    elif cmd == "pick":
        cmd_pick(argv[2], argv[3])
    elif cmd == "field":
        cmd_field(argv[2], argv[3])
    elif cmd == "assets":
        cmd_assets(argv[2])
    elif cmd == "payload":
        cmd_payload(argv[2], argv[3], argv[4], argv[5], argv[6], argv[7], argv[8])
    elif cmd == "urlquote":
        sys.stdout.write(urllib.parse.quote(argv[2], safe="") + "\n")
    else:
        sys.exit(2)


main(sys.argv)
PY

# api_call <GET|POST|PATCH|DELETE> <path> <响应落盘文件> [JSON 请求体文件]
# 打印 HTTP 状态码；路径不带 https://api.github.com 前缀
api_call() {
  local method="$1" path="$2" out="$3" payload="${4:-}" status
  local args=(-sS -o "$out" -w '%{http_code}' -X "$method"
    -H "Accept: application/vnd.github+json"
    -H "X-GitHub-Api-Version: 2022-11-28")
  if [ -n "$PROXY" ]; then
    args+=(--proxy "$PROXY")
  fi
  if [ -n "$TOKEN" ]; then
    args+=(-H "Authorization: Bearer $TOKEN")
  fi
  if [ -n "$payload" ]; then
    args+=(--data-binary "@$payload" -H "Content-Type: application/json")
  fi
  if ! status="$(curl "${args[@]}" "$API_BASE$path")"; then
    die "请求失败: $method $path（网络或 TLS 问题）$PROXY_HINT"
  fi
  printf '%s' "$status"
}

# probe_repo <owner/repo>：仓库本身能否被当前身份看到（200=可见，404=看不见）
# GitHub 对「无权访问的私有仓库」和「不存在的仓库」都回 404，Release 接口的 404 不能直接
# 当成「没有 Release」，先探一下仓库，才能给出准确的原因。
probe_repo() {
  api_call GET "/repos/$1" repo_probe.json
}

die_repo_unvisible() {
  local repo="$1" code="$2"
  if [ "$code" = "404" ]; then
    if [ -z "$TOKEN" ]; then
      die "看不到仓库 $repo（HTTP 404）：没有令牌时 GitHub 对私有仓库一律回 404，不代表仓库不存在或没有 Release。先设置 GH_TOKEN，或在本机用 gh / HTTPS 方式登录过 GitHub 再重试"
    fi
    die "当前令牌看不到仓库 $repo（HTTP 404）：令牌没有该仓库的权限，或仓库名写错"
  fi
  die "探测仓库 $repo 失败（HTTP $code），先检查网络 / 代理: $(brief repo_probe.json)"
}

# fetch_asset <资产 API URL> <本地相对路径> <期望字节数>
fetch_asset() {
  local url="$1" out="$2" expected="$3" status actual
  local args=(-sS -L -o "$out" -w '%{http_code}' -H "Accept: application/octet-stream")
  if [ -n "$PROXY" ]; then
    args+=(--proxy "$PROXY")
  fi
  if [ -n "$TOKEN" ]; then
    args+=(-H "Authorization: Bearer $TOKEN")
  fi
  if ! status="$(curl "${args[@]}" "$url")"; then
    die "下载失败: $url$PROXY_HINT"
  fi
  [ "$status" = "200" ] || die "下载附件失败（HTTP $status）: $url"
  actual="$(wc -c < "$out" | tr -d ' \r\n')"
  [ "$actual" = "$expected" ] || die "附件大小不一致，下载可能被截断: 期望 $expected 实际 $actual"
}

# upload_asset <目标 Release id> <本地相对路径> <附件名>
upload_asset() {
  local release_id="$1" file="$2" name="$3" status encoded
  encoded="$($PY json_helper.py urlquote "$name")"
  local args=(-sS -o upload.json -w '%{http_code}' -X POST
    -H "Accept: application/vnd.github+json"
    -H "X-GitHub-Api-Version: 2022-11-28"
    -H "Content-Type: application/octet-stream"
    --data-binary "@$file")
  if [ -n "$PROXY" ]; then
    args+=(--proxy "$PROXY")
  fi
  if [ -n "$TOKEN" ]; then
    args+=(-H "Authorization: Bearer $TOKEN")
  fi
  if ! status="$(curl "${args[@]}" "$UPLOAD_BASE/repos/$DST_REPO/releases/$release_id/assets?name=$encoded")"; then
    die "上传失败: $name$PROXY_HINT"
  fi
  [ "$status" = "201" ] || die "上传附件 $name 失败（HTTP $status）: $(brief upload.json)"
}

log "源仓库  : $SRC_REPO"
log "目标仓库: $DST_REPO"
log "代理    : ${PROXY:-直连}"

# 1. 定位源仓库这次要镜像的 Release
if [ -n "$TAG" ]; then
  tag_quoted="$($PY json_helper.py urlquote "$TAG")"
  status="$(api_call GET "/repos/$SRC_REPO/releases/tags/$tag_quoted" src.json)"
  if [ "$status" != "200" ]; then
    probe_status="$(probe_repo "$SRC_REPO")"
    [ "$probe_status" = "200" ] || die_repo_unvisible "$SRC_REPO" "$probe_status"
    die "源仓库没有 tag 为 $TAG 的 Release（HTTP $status，仓库本身可见）: $(brief src.json)"
  fi
else
  status="$(api_call GET "/repos/$SRC_REPO/releases/latest" src.json)"
  if [ "$status" != "200" ]; then
    # 先确认仓库本身可见：私有仓库在无令牌时会一律 404，和「没有 Release」不是一回事
    probe_status="$(probe_repo "$SRC_REPO")"
    [ "$probe_status" = "200" ] || die_repo_unvisible "$SRC_REPO" "$probe_status"
    log "源仓库没有 latest Release（HTTP $status，仓库本身可见），回退到最近一条已发布 Release"
    status="$(api_call GET "/repos/$SRC_REPO/releases?per_page=30" releases.json)"
    [ "$status" = "200" ] || die "读取源仓库 Release 列表失败（HTTP $status）$AUTH_HINT: $(brief releases.json)"
    $PY json_helper.py pick releases.json src.json || die "源仓库可见，但没有已发布的 Release（列表里全是草稿或为空）"
  fi
fi

$PY json_helper.py meta src.json src_meta
TAG_NAME="$(cat src_meta/tag)"
REL_NAME="$(cat src_meta/name)"
PRERELEASE="$(cat src_meta/prerelease)"
SRC_URL="$(cat src_meta/html_url)"
ASSET_COUNT="$(wc -l < src_meta/assets.tsv | tr -d ' \r\n')"

log "源发布  : $TAG_NAME  $REL_NAME"
log "附件    : $ASSET_COUNT 个  $SRC_URL"

# 2. 说明正文（可选追加来源行，便于公开仓库用户追溯）
cp src_meta/body.md body.final.md
if [ "$ADD_FOOTER" = "1" ]; then
  if [ -s src_meta/body.md ]; then
    printf '\n\n' >> body.final.md
  fi
  printf -- '---\n\n以上说明与附件镜像自上游 %s 的 Release `%s`。\n' "$SRC_REPO" "$TAG_NAME" >> body.final.md
fi

# 3. 目标仓库里是否已有同名 Release
tag_path="$($PY json_helper.py urlquote "$TAG_NAME")"
status="$(api_call GET "/repos/$DST_REPO/releases/tags/$tag_path" dst.json)"
case "$status" in
  200)
    DST_STATE=update
    DST_ID="$($PY json_helper.py field dst.json id)"
    log "目标状态: 已有 Release $TAG_NAME（id=$DST_ID），将更新标题/说明并覆盖同名附件"
    ;;
  404)
    DST_STATE=create
    DST_ID=""
    log "目标状态: 新建 Release $TAG_NAME（tag 指向 ${DST_REF:-目标仓库默认分支}）"
    ;;
  *)
    die "读取目标仓库 Release 失败（HTTP $status）$AUTH_HINT: $(brief dst.json)"
    ;;
esac

# 4. 计划清单（--dry-run 到这里结束）
if [ -s src_meta/assets.tsv ]; then
  while IFS=$'\t' read -r asset_id asset_name asset_size asset_url; do
    [ -n "$asset_name" ] || continue
    log "  - $asset_name（$asset_size 字节）"
  done < src_meta/assets.tsv
fi

$PY json_helper.py payload "$DST_STATE" payload.json "$TAG_NAME" "$DST_REF" "$REL_NAME" "$PRERELEASE" body.final.md

if [ "$DRY_RUN" = "1" ]; then
  log "dry-run: 未写入 $DST_REPO"
  exit 0
fi

# 5. 建 / 更新目标 Release（mark latest 由 payload 里的 make_latest 控制）
if [ "$DST_STATE" = "create" ]; then
  status="$(api_call POST "/repos/$DST_REPO/releases" dst_resp.json payload.json)"
  if [ "$status" != "201" ]; then
    if [ "$status" = "404" ]; then
      die_repo_unvisible "$DST_REPO" "$status"
    fi
    die "创建 Release 失败（HTTP $status）$AUTH_HINT: $(brief dst_resp.json)"
  fi
  DST_ID="$($PY json_helper.py field dst_resp.json id)"
else
  status="$(api_call PATCH "/repos/$DST_REPO/releases/$DST_ID" dst_resp.json payload.json)"
  [ "$status" = "200" ] || die "更新 Release 失败（HTTP $status）$AUTH_HINT: $(brief dst_resp.json)"
fi

# 6. 逐个附件：目标同名先删（API 不接受重名上传），再下载→上传→删本地
: > dst_assets.tsv
if [ "$DST_STATE" = "update" ]; then
  $PY json_helper.py assets dst.json > dst_assets.tsv
fi

mkdir -p assets
UPLOADED=0
if [ -s src_meta/assets.tsv ]; then
  while IFS=$'\t' read -r asset_id asset_name asset_size asset_url; do
    [ -n "$asset_name" ] || continue
    old_id="$(awk -F'\t' -v want="$asset_name" '$2 == want { print $1; exit }' dst_assets.tsv)"
    if [ -n "$old_id" ]; then
      status="$(api_call DELETE "/repos/$DST_REPO/releases/assets/$old_id" del.json)"
      [ "$status" = "204" ] || die "删除目标仓库旧附件 $asset_name 失败（HTTP $status）: $(brief del.json)"
      log "  替换 $asset_name"
    else
      log "  上传 $asset_name"
    fi
    fetch_asset "$asset_url" "assets/$asset_name" "$asset_size"
    upload_asset "$DST_ID" "assets/$asset_name" "$asset_name"
    rm -f "assets/$asset_name"
    UPLOADED=$((UPLOADED + 1))
  done < src_meta/assets.tsv
fi

DST_URL="$($PY json_helper.py field dst_resp.json html_url)"
log "完成    : 已镜像 $UPLOADED 个附件 -> $DST_URL"
if [ "$PRERELEASE" = "1" ]; then
  log "注意    : 源发布是 pre-release，目标仓库同样标为 pre-release（GitHub 不会把它设成 latest）"
fi

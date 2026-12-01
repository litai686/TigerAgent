#!/usr/bin/env bash
# 一键部署 tigerAgent 服务端（Linux / systemd）：
#   1. 按当前系统架构（Linux x86_64）解析 GitHub 最新 Release，下载 *_server.tar.gz 并校验 sha256
#   2. 安装二进制到 /usr/local/bin/tigerAgent，准备数据目录 /var/lib/tigerAgent
#   3. 生成 /etc/systemd/system/tiger.service 并 enable --now：立即启动、开机自动启动、崩溃自动拉起
#   4. 启动后打印远程访问地址、本地地址与 Web 登录 token
#   5. 重复执行即检测更新：已安装版本与最新 Release 不同才下载并重启；相同则只确保服务在运行
#
# 用法：
#   curl -fsSL https://raw.githubusercontent.com/litai686/TigerAgent/main/install.sh | sudo bash
#   bash install.sh        # 非 root 自动 sudo 提权
#   sudo bash install.sh
#
# 环境变量（括号内为默认值）：
#   TIGER_REPO          GitHub 仓库（litai686/TigerAgent）
#   TIGER_VERSION       latest 或指定版本 / 标签，如 0.6.4、v0.6.4（latest）
#   TIGER_HOST          监听地址（tcp://:6464，host 留空 = IPv4 + IPv6 全部网卡）
#   TIGER_INSTALL_DIR   二进制安装目录（/usr/local/bin）
#   TIGER_DATA_DIR      运行时数据目录（/var/lib/tigerAgent）
#   TIGER_SERVICE_NAME  systemd 服务名（tiger，即 tiger.service）
#   TIGER_SERVICE_USER  服务运行用户（默认 sudo 调用者，否则 root）
#   TIGER_DEBUG=1       服务端以 --debug 启动
#   TIGER_FORCE=1       忽略已安装版本，强制重新下载
#   GITHUB_TOKEN        可选；GitHub API 限流时提升额度
set -euo pipefail

REPO="${TIGER_REPO:-litai686/TigerAgent}"
WANT_VERSION="${TIGER_VERSION:-latest}"
LISTEN="${TIGER_HOST:-tcp://:6464}"
INSTALL_DIR="${TIGER_INSTALL_DIR:-/usr/local/bin}"
DATA_DIR_OVERRIDE="${TIGER_DATA_DIR:-}"
DATA_DIR="${DATA_DIR_OVERRIDE:-/var/lib/tigerAgent}"
SERVICE_NAME="${TIGER_SERVICE_NAME:-tiger}"
SERVICE_NAME="${SERVICE_NAME%.service}"
FORCE_INSTALL="${TIGER_FORCE:-0}"
DEBUG_FLAG="${TIGER_DEBUG:-0}"

log() { printf '==> %s\n' "$*" >&2; }
warn() { printf '警告: %s\n' "$*" >&2; }
die() { printf '错误: %s\n' "$*" >&2; exit 1; }

case "$SERVICE_NAME" in
  ''|*[!A-Za-z0-9_.@-]*) die "TIGER_SERVICE_NAME 只能包含字母、数字和 _ . @ -（当前：$SERVICE_NAME）" ;;
esac
case "$INSTALL_DIR" in
  /*) ;;
  *) die "TIGER_INSTALL_DIR 必须是绝对路径（当前：$INSTALL_DIR）" ;;
esac
case "$DATA_DIR" in
  /) die "TIGER_DATA_DIR 不能是 /" ;;
  /*) ;;
  *) die "TIGER_DATA_DIR 必须是绝对路径（当前：$DATA_DIR）" ;;
esac
case "$LISTEN" in
  tcp://*) ;;
  *) die "TIGER_HOST 只支持 tcp://host:port（当前：$LISTEN）" ;;
esac
HOSTPORT="${LISTEN#tcp://}"
case "$HOSTPORT" in
  *:*) PORT="${HOSTPORT##*:}"; BIND_HOST="${HOSTPORT%:*}" ;;
  *) die "TIGER_HOST 需要 host:port 形式（如 tcp://:6464）：$LISTEN" ;;
esac
case "$PORT" in
  ''|*[!0-9]*) die "无法从 TIGER_HOST 解析端口：$LISTEN" ;;
esac

# ---------- 提权 ----------
# systemd 系统级单元必须 root：非 root 执行时自动用 sudo 重跑，并透传 TIGER_* 环境变量。
if [ "$(id -u)" -ne 0 ]; then
  command -v sudo >/dev/null 2>&1 || die "需要 root 权限：请用 sudo bash install.sh 执行"
  [ -f "$0" ] || die "无法定位脚本文件：非 root 通过管道执行时请改用 curl ... | sudo bash，或下载后执行 sudo bash install.sh"
  SELF="$(cd "$(dirname "$0")" && pwd)/$(basename "$0")"
  ENV_VARS=()
  for v in TIGER_REPO TIGER_VERSION TIGER_HOST TIGER_INSTALL_DIR TIGER_DATA_DIR \
           TIGER_SERVICE_NAME TIGER_SERVICE_USER TIGER_FORCE TIGER_DEBUG GITHUB_TOKEN; do
    val="$(printenv "$v" 2>/dev/null || true)"
    if [ -n "$val" ]; then
      ENV_VARS+=("$v=$val")
    fi
  done
  log "需要 root 权限，使用 sudo 重新执行本脚本"
  if [ "${#ENV_VARS[@]}" -gt 0 ]; then
    exec sudo env "${ENV_VARS[@]}" bash "$SELF" "$@"
  fi
  exec sudo bash "$SELF" "$@"
fi

# ---------- 环境检查 ----------
OS_RAW="$(uname -s)"
[ "$OS_RAW" = Linux ] || die "本脚本只支持 Linux + systemd（当前：$OS_RAW）；macOS 请用 scripts/install-server.sh"

ARCH_RAW="$(uname -m)"
case "$ARCH_RAW" in
  x86_64|amd64) ARCH_NAME=x86_64 ;;
  arm64|aarch64) die "官方 Release 未发布 Linux arm64 产物（CI 只构建 Linux x86_64），无法自动部署" ;;
  *) die "不支持的 CPU 架构 $ARCH_RAW：官方 Release 只提供 Linux x86_64" ;;
esac

command -v systemctl >/dev/null 2>&1 || die "未找到 systemctl：当前环境没有 systemd"
[ -d /run/systemd/system ] || die "systemd 未作为 init 运行（容器 / chroot 环境），无法创建系统服务"

command -v tar >/dev/null 2>&1 || die "需要 tar 解压 Release 产物"

if command -v curl >/dev/null 2>&1; then
  HTTP_TOOL=curl
elif command -v wget >/dev/null 2>&1; then
  HTTP_TOOL=wget
else
  die "需要 curl 或 wget 之一下载 Release"
fi

if command -v sha256sum >/dev/null 2>&1; then
  SHA_TOOL=sha256sum
elif command -v shasum >/dev/null 2>&1; then
  SHA_TOOL=shasum
elif command -v openssl >/dev/null 2>&1; then
  SHA_TOOL=openssl
else
  die "需要 sha256sum / shasum / openssl 之一校验下载产物"
fi

# ---------- 服务身份与路径 ----------
SERVICE_USER="${TIGER_SERVICE_USER:-${SUDO_USER:-root}}"
id -u "$SERVICE_USER" >/dev/null 2>&1 || die "服务用户 $SERVICE_USER 不存在（可用 TIGER_SERVICE_USER 指定）"
SERVICE_GROUP="$(id -gn "$SERVICE_USER")"

user_home() {
  local h=""
  if command -v getent >/dev/null 2>&1; then
    h="$(getent passwd "$1" 2>/dev/null | cut -d: -f6 || true)"
  fi
  if [ -z "$h" ]; then
    if [ "$1" = root ]; then h=/root; else h="/home/$1"; fi
  fi
  printf '%s' "$h"
}

SERVICE_HOME="$(user_home "$SERVICE_USER")"
BIN_PATH="$INSTALL_DIR/tigerAgent"
UNIT_PATH="/etc/systemd/system/$SERVICE_NAME.service"
GLOBAL_DATA_DIR="$SERVICE_HOME/.local/share/tigerAgent"
TOKEN_FILE="$GLOBAL_DATA_DIR/web/tokens.json"
APP_LOG="$SERVICE_HOME/.cache/tigerAgent/tigerAgent.jsonl"

# 迁移 install-server.sh 的旧数据目录（sessions / SQLite 等）：未显式指定且新目录还没配置时沿用。
if [ -z "$DATA_DIR_OVERRIDE" ] && [ ! -f "$DATA_DIR/tigerAgent.json" ] \
   && [ -f "$GLOBAL_DATA_DIR/data/tigerAgent.json" ]; then
  DATA_DIR="$GLOBAL_DATA_DIR/data"
  log "沿用已有数据目录 $DATA_DIR（迁移自 scripts/install-server.sh；可用 TIGER_DATA_DIR 覆盖）"
fi

# ---------- 下载工具 ----------
sha256_of() {
  case "$SHA_TOOL" in
    sha256sum) sha256sum "$1" | awk '{print $1}' ;;
    shasum) shasum -a 256 "$1" | awk '{print $1}' ;;
    openssl) openssl dgst -sha256 "$1" | sed 's/^.*= //' ;;
  esac
}

http_get() {
  if [ "$HTTP_TOOL" = curl ]; then
    if [ -n "${GITHUB_TOKEN:-}" ]; then
      curl -fsSL -H "Authorization: Bearer ${GITHUB_TOKEN}" "$1"
    else
      curl -fsSL "$1"
    fi
  else
    wget -qO- "$1"
  fi
}

# 把 GitHub 的 /releases/latest 302 跟随到最终 URL，作为 API 被限流时的兜底。
http_final_url() {
  if [ "$HTTP_TOOL" = curl ]; then
    curl -fsSIL -o /dev/null -w '%{url_effective}' "$1" 2>/dev/null
  else
    wget -S --spider "$1" 2>&1 | awk 'tolower($1) == "location:" {print $2}' | tail -n 1
  fi
}

download_file() {
  if [ "$HTTP_TOOL" = curl ]; then
    curl -fL --retry 3 --connect-timeout 20 -o "$2" "$1"
  else
    wget -q --tries=3 -O "$2" "$1"
  fi
}

# ---------- 版本解析 ----------
log "系统识别：Linux_${ARCH_NAME}，服务用户：${SERVICE_USER}"

if [ "$WANT_VERSION" = latest ]; then
  log "查询 ${REPO} 的最新 Release"
  TAG=""
  API_JSON="$(http_get "https://api.github.com/repos/${REPO}/releases/latest" 2>/dev/null || true)"
  if [ -n "$API_JSON" ]; then
    TAG="$(printf '%s' "$API_JSON" | sed -n 's/.*"tag_name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -n 1)"
  fi
  if [ -z "$TAG" ]; then
    FINAL_URL="$(http_final_url "https://github.com/${REPO}/releases/latest" || true)"
    case "$FINAL_URL" in
      */tag/*) TAG="${FINAL_URL##*/tag/}" ;;
    esac
  fi
  [ -n "$TAG" ] || die "无法解析最新 Release（仓库 ${REPO} 不存在 / 无 Release，或 GitHub API 被限流）：可设置 GITHUB_TOKEN 后重试，或用 TIGER_VERSION=0.0.9 指定版本"
else
  TAG="v${WANT_VERSION#v}"
fi

VERSION="${TAG#v}"
ASSET="tigerAgent_${VERSION}_Linux_${ARCH_NAME}_server.tar.gz"
BASE_URL="https://github.com/${REPO}/releases/download/${TAG}"
log "目标版本：${TAG}，产物：${ASSET}"

# ---------- 是否已是最新 ----------
# CI 产物形如 0.0.1-<commit>；Release 版本是 0.0.1 时两者视为同一版本。
installed_bin_version() {
  "$BIN_PATH" --version 2>/dev/null | tail -n 1 | awk '{print $NF}'
}

version_matches() {
  [ "$1" = "$2" ] && return 0
  case "$1" in
    "$2"-*) return 0 ;;
  esac
  return 1
}

NEED_INSTALL=1
INSTALLED_VERSION=""
if [ -x "$BIN_PATH" ]; then
  INSTALLED_VERSION="$(installed_bin_version || true)"
fi
if [ "$FORCE_INSTALL" = "1" ]; then
  log "TIGER_FORCE=1，强制重新下载安装"
elif [ -n "$INSTALLED_VERSION" ] && version_matches "$INSTALLED_VERSION" "$VERSION"; then
  NEED_INSTALL=0
  log "已安装 ${INSTALLED_VERSION}，与最新版本一致，跳过下载"
else
  if [ -n "$INSTALLED_VERSION" ]; then
    log "发现新版本：${INSTALLED_VERSION} → ${VERSION}"
  else
    log "全新安装 ${VERSION}"
  fi
fi

# ---------- 下载、校验与解压 ----------
TMP_DIR="$(mktemp -d 2>/dev/null || mktemp -d -t tigerAgent)"
cleanup() { rm -rf "$TMP_DIR"; }
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

if [ "$NEED_INSTALL" = "1" ]; then
  log "下载 ${BASE_URL}/${ASSET}"
  download_file "${BASE_URL}/${ASSET}" "$TMP_DIR/$ASSET" \
    || die "下载失败：${BASE_URL}/${ASSET}（该版本可能没有 Linux_${ARCH_NAME} 产物）"
  download_file "${BASE_URL}/checksums.txt" "$TMP_DIR/checksums.txt" \
    || die "下载 checksums.txt 失败：${BASE_URL}/checksums.txt"

  EXPECTED="$(awk -v name="$ASSET" '$2 == name { print $1; exit }' "$TMP_DIR/checksums.txt")"
  [ -n "$EXPECTED" ] || die "checksums.txt 中没有 $ASSET 的校验值"
  ACTUAL="$(sha256_of "$TMP_DIR/$ASSET")"
  [ "$ACTUAL" = "$EXPECTED" ] || die "sha256 校验失败：期望 $EXPECTED，实际 $ACTUAL"
  log "sha256 校验通过"

  mkdir -p "$TMP_DIR/extract"
  tar -xzf "$TMP_DIR/$ASSET" -C "$TMP_DIR/extract" || die "解压 ${ASSET} 失败"
  SRC_BIN="$(find "$TMP_DIR/extract" -type f -name tigerAgent | head -n 1 || true)"
  [ -n "$SRC_BIN" ] || die "压缩包中未找到 tigerAgent 可执行文件"
fi

# ---------- 安装二进制 ----------
# 先写临时文件再 rename：正在运行的旧进程也能安全替换（避免 ETXTBSY）。
if [ "$NEED_INSTALL" = "1" ]; then
  mkdir -p "$INSTALL_DIR" || die "无法创建安装目录 $INSTALL_DIR"
  cp "$SRC_BIN" "$INSTALL_DIR/.tigerAgent.new.$$"
  chmod 0755 "$INSTALL_DIR/.tigerAgent.new.$$"
  mv -f "$INSTALL_DIR/.tigerAgent.new.$$" "$BIN_PATH"
  log "已安装 $BIN_PATH"
fi
[ -x "$BIN_PATH" ] || die "$BIN_PATH 不可执行（可设 TIGER_FORCE=1 重新安装）"

# ---------- 数据目录 ----------
mkdir -p "$DATA_DIR" || die "无法创建数据目录 $DATA_DIR"
chmod 0700 "$DATA_DIR" 2>/dev/null || true
chown -R "$SERVICE_USER:$SERVICE_GROUP" "$DATA_DIR" 2>/dev/null \
  || warn "无法把 $DATA_DIR 交给 $SERVICE_USER:$SERVICE_GROUP，服务可能缺少写权限"

# 全局数据目录（token / 服务端写入的 tigerAgent.json；unit 里显式指定，保证路径可预期）。
mkdir -p "$GLOBAL_DATA_DIR" || die "无法创建全局数据目录 $GLOBAL_DATA_DIR"
chmod 0700 "$GLOBAL_DATA_DIR" 2>/dev/null || true
chown "$SERVICE_USER:$SERVICE_GROUP" "$GLOBAL_DATA_DIR" 2>/dev/null \
  || warn "无法把 $GLOBAL_DATA_DIR 交给 $SERVICE_USER:$SERVICE_GROUP"

# ---------- 写入 systemd unit ----------
# unit 里的 % 会被当成 specifier，路径中的 % 需要写成 %%。
sd_escape() { printf '%s' "$1" | sed 's/%/%%/g'; }

EXEC_ARGS="--host \"$(sd_escape "$LISTEN")\" --data-dir \"$(sd_escape "$DATA_DIR")\""
if [ "$DEBUG_FLAG" = "1" ]; then
  EXEC_ARGS="$EXEC_ARGS --debug"
fi

{
  printf '# 由根目录 install.sh 生成；重新执行脚本会覆盖本文件\n'
  printf '[Unit]\n'
  printf 'Description=tigerAgent server\n'
  printf 'After=network-online.target\n'
  printf 'Wants=network-online.target\n'
  printf '\n[Service]\n'
  printf 'Type=simple\n'
  printf 'User=%s\nGroup=%s\n' "$SERVICE_USER" "$SERVICE_GROUP"
  printf 'Environment="HOME=%s"\n' "$(sd_escape "$SERVICE_HOME")"
  printf 'Environment="TIGERAGENT_GLOBAL_DATA=%s"\n' "$(sd_escape "$GLOBAL_DATA_DIR")"
  printf 'ExecStart="%s" %s\n' "$(sd_escape "$BIN_PATH")" "$EXEC_ARGS"
  printf 'Restart=on-failure\n'
  printf 'RestartSec=3\n'
  printf 'KillSignal=SIGTERM\n'
  printf 'TimeoutStopSec=20\n'
  printf '\n[Install]\n'
  printf 'WantedBy=multi-user.target\n'
} > "$TMP_DIR/unit.new"

UNIT_CHANGED=0
NEW_UNIT="$(cat "$TMP_DIR/unit.new")"
if [ -f "$UNIT_PATH" ] && [ "$(cat "$UNIT_PATH")" = "$NEW_UNIT" ]; then
  log "unit 未变化：$UNIT_PATH"
else
  cp "$TMP_DIR/unit.new" "$UNIT_PATH" || die "无法写入 $UNIT_PATH"
  chmod 0644 "$UNIT_PATH" 2>/dev/null || true
  UNIT_CHANGED=1
  log "已写入 unit：$UNIT_PATH"
fi
systemctl daemon-reload || die "systemctl daemon-reload 失败"

# ---------- 旧实例与端口 ----------
port_open() {
  (exec 3<>"/dev/tcp/127.0.0.1/$1") 2>/dev/null
}

wait_port_free() {
  local i=0
  while [ "$i" -lt 20 ]; do
    port_open "$PORT" || return 0
    i=$((i + 1))
    sleep 0.5
  done
  return 1
}

# 迁移旧部署：scripts/install-server-systemd.sh 装过 tigerAgent 单元时先停掉，避免端口冲突。
stop_legacy_units() {
  if [ "$SERVICE_NAME" != tigerAgent ] && systemctl cat tigerAgent.service >/dev/null 2>&1; then
    if systemctl is-active --quiet tigerAgent; then
      log "停止旧的 tigerAgent.service（避免端口冲突）"
      systemctl disable --now tigerAgent >/dev/null 2>&1 || true
    elif systemctl is-enabled --quiet tigerAgent 2>/dev/null; then
      systemctl disable tigerAgent >/dev/null 2>&1 || true
    fi
  fi
  if [ -n "${SUDO_USER:-}" ] && [ "$SUDO_USER" != root ]; then
    local uid home
    uid="$(id -u "$SUDO_USER" 2>/dev/null || true)"
    home="$(user_home "$SUDO_USER")"
    if [ -n "$uid" ] && [ -f "$home/.config/systemd/user/tigerAgent.service" ] \
       && command -v runuser >/dev/null 2>&1; then
      if runuser -u "$SUDO_USER" -- env "XDG_RUNTIME_DIR=/run/user/$uid" \
           systemctl --user disable --now tigerAgent >/dev/null 2>&1; then
        log "已停用 $SUDO_USER 的旧用户级单元 tigerAgent.service"
      else
        warn "未能停用 $SUDO_USER 的旧用户级单元 tigerAgent.service，重启后可能与 $SERVICE_NAME 抢端口"
      fi
    fi
  fi
}

# 迁移旧部署：旧单元正在运行 / 已设为开机自启时先停掉，避免与新 tiger.service 抢端口。
stop_legacy_units

# ---------- 开机自启 ----------
systemctl enable "$SERVICE_NAME" >/dev/null || die "systemctl enable $SERVICE_NAME 失败"
ENABLED_STATE="$(systemctl is-enabled "$SERVICE_NAME" 2>/dev/null || true)"
case "$ENABLED_STATE" in
  enabled) ;;
  *) die "未能加入开机自启（systemctl is-enabled 返回：${ENABLED_STATE:-空}）" ;;
esac

# ---------- 启动 / 重启 ----------
NEED_RESTART=0
if [ "$NEED_INSTALL" = "1" ] || [ "$UNIT_CHANGED" = "1" ]; then
  NEED_RESTART=1
fi
if ! systemctl is-active --quiet "$SERVICE_NAME"; then
  NEED_RESTART=1
fi

START_MARK=""
if [ "$NEED_RESTART" = "1" ]; then
  if ! systemctl is-active --quiet "$SERVICE_NAME"; then
    if ! wait_port_free; then
      die "端口 $PORT 已被其他进程占用（可能是手动 nohup 启动的旧实例）：请先停止它（ss -ltnp | grep :$PORT）后重跑"
    fi
  fi
  START_MARK="$(date '+%Y-%m-%d %H:%M:%S')"
  log "启动 $SERVICE_NAME"
  if ! systemctl restart "$SERVICE_NAME"; then
    printf '\n服务日志（最后 40 行）：\n' >&2
    journalctl -u "$SERVICE_NAME" -n 40 --no-pager -o cat 2>/dev/null | sed 's/^/  /' >&2 || true
    die "systemctl restart $SERVICE_NAME 失败"
  fi
else
  log "$SERVICE_NAME 已在运行，无需重启"
fi

# ---------- 存活性 / 健康检查 ----------
journal_tail() {
  local since="${1:-}"
  if [ -n "$since" ]; then
    journalctl -u "$SERVICE_NAME" -n 200 --no-pager -o cat --since "$since" 2>/dev/null || true
  else
    journalctl -u "$SERVICE_NAME" -n 200 --no-pager -o cat 2>/dev/null || true
  fi
}

ACTIVE_OK=0
for _ in 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 19 20 21 22 23 24 25 26 27 28 29 30; do
  if systemctl is-active --quiet "$SERVICE_NAME"; then
    ACTIVE_OK=1
    break
  fi
  sleep 0.5
done
if [ "$ACTIVE_OK" -ne 1 ]; then
  printf '\n服务日志（最后 40 行）：\n' >&2
  journal_tail "$START_MARK" | tail -n 40 | sed 's/^/  /' >&2 || true
  if [ -f "$APP_LOG" ]; then
    printf '应用日志（最后 30 行）：\n' >&2
    tail -n 30 "$APP_LOG" >&2 || true
  fi
  die "$SERVICE_NAME 启动后未处于 active 状态"
fi

if command -v curl >/dev/null 2>&1; then
  # /v1/health 需要登录 cookie，未带凭据时返回 401；只要收到 HTTP 响应就说明监听正常。
  HEALTHY=0
  for _ in 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 19 20 21 22 23 24 25 26 27 28 29 30 31 32 33 34 35 36 37 38 39 40; do
    CODE="$(curl -s -o /dev/null -w '%{http_code}' --max-time 2 "http://127.0.0.1:${PORT}/v1/health" 2>/dev/null || true)"
    if [ -n "$CODE" ] && [ "$CODE" != "000" ]; then
      HEALTHY=1
      break
    fi
    sleep 0.5
  done
  if [ "$HEALTHY" -ne 1 ]; then
    printf '\n服务日志（最后 40 行）：\n' >&2
    journal_tail "$START_MARK" | tail -n 40 | sed 's/^/  /' >&2 || true
    die "健康检查失败：http://127.0.0.1:${PORT}/v1/health 无响应（端口被占用或启动参数错误）"
  fi
else
  warn "未找到 curl，跳过 /v1/health 健康检查（已确认 $SERVICE_NAME 为 active）"
fi

# ---------- 读取 token ----------
TOKEN=""
if [ -f "$TOKEN_FILE" ]; then
  TOKEN="$(sed -n 's/.*"token"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' "$TOKEN_FILE" | head -n 1)"
fi
if [ -z "$TOKEN" ] && [ -n "$START_MARK" ]; then
  TOKEN="$(journal_tail "$START_MARK" | sed -n 's/^Web token: //p' | head -n 1)"
fi
if [ -z "$TOKEN" ]; then
  TOKEN="$(journal_tail | sed -n 's/^Web token: //p' | head -n 1)"
fi

# ---------- 访问地址 ----------
detect_remote_ip() {
  local ip=""
  # 优先取默认路由的出口地址（多网卡 / Docker 环境下比 hostname -I 更接近真实访问地址）。
  if command -v ip >/dev/null 2>&1; then
    ip="$(ip route get 1.1.1.1 2>/dev/null | awk '{for (i = 1; i <= NF; i++) if ($i == "src") { print $(i + 1); exit }}' || true)"
  fi
  if [ -z "$ip" ] && command -v hostname >/dev/null 2>&1; then
    ip="$(hostname -I 2>/dev/null | awk '
      {
        for (i = 1; i <= NF; i++) {
          if ($i ~ /^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$/ && $i !~ /^127\./) { print $i; found = 1; exit }
          if (v6 == "" && $i != "::1" && $i !~ /^fe80:/) v6 = $i
        }
      }
      END { if (!found && v6 != "") print v6 }' || true)"
  fi
  printf '%s' "${ip:-127.0.0.1}"
}

REMOTE_IP="$(detect_remote_ip)"
case "$BIND_HOST" in
  ''|0.0.0.0|'::'|'*'|'[::]') ACCESS_HOST="$REMOTE_IP" ;;
  *) ACCESS_HOST="$BIND_HOST" ;;
esac
case "$ACCESS_HOST" in
  \[*\]) ;;
  *:*) ACCESS_HOST="[$ACCESS_HOST]" ;;
esac

# ---------- 结果 ----------
printf '\n'
printf 'tigerAgent 服务端部署完成\n'
if [ "$NEED_INSTALL" = "1" ] && [ -n "$INSTALLED_VERSION" ]; then
  printf '  版本:      %s → %s（已更新）\n' "$INSTALLED_VERSION" "$VERSION"
elif [ "$NEED_INSTALL" = "1" ]; then
  printf '  版本:      %s（全新安装）\n' "$VERSION"
else
  printf '  版本:      %s（已是最新）\n' "$INSTALLED_VERSION"
fi
printf '  访问地址:  http://%s:%s/app/\n' "$ACCESS_HOST" "$PORT"
printf '  本地地址:  http://127.0.0.1:%s/app/\n' "$PORT"
if [ -n "$TOKEN" ]; then
  printf '  Web token: %s\n' "$TOKEN"
else
  printf '  Web token: 未读取到，可执行 journalctl -u %s --no-pager | grep "Web token:" 查看\n' "$SERVICE_NAME"
fi
printf '  服务:      %s.service（运行中，已开机自启）\n' "$SERVICE_NAME"
printf '  二进制:    %s\n' "$BIN_PATH"
printf '  数据目录:  %s\n' "$DATA_DIR"
printf '  配置文件:  %s\n' "$GLOBAL_DATA_DIR/tigerAgent.json"
printf '  服务日志:  journalctl -u %s -f（应用日志：%s）\n' "$SERVICE_NAME" "$APP_LOG"
printf '  服务控制:  systemctl restart|stop|status %s\n' "$SERVICE_NAME"
printf '  轮换token: sudo -u %s env HOME=%s TIGERAGENT_GLOBAL_DATA=%s %s --rotate-token && systemctl restart %s\n' \
  "$SERVICE_USER" "$SERVICE_HOME" "$GLOBAL_DATA_DIR" "$BIN_PATH" "$SERVICE_NAME"

case "$BIND_HOST" in
  127.0.0.1|localhost|'[::1]'|'::1')
    printf '\n'
    warn "服务只监听回环地址，远程无法访问；需要远程访问时用 TIGER_HOST=tcp://:6464 重新执行"
    ;;
esac
if [ -z "${SUDO_USER:-}" ] && [ "$SERVICE_USER" = root ]; then
  printf '\n'
  warn "服务以 root 运行，服务端派生的命令也将以 root 执行；建议用 sudo 从普通用户执行（自动用 SUDO_USER）"
fi
printf '\n'
warn "HTTP 为明文传输：请只在内网 / VPN / SSH 隧道中使用，或前置 TLS 反向代理；token 等同于完整权限，请勿外传"

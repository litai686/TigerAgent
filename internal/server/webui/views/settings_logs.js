// 设置 → 服务端日志：查看 / 下载 / 清空
//
// 服务端可能运行在另一台机器（TCP + TLS 远程部署），浏览器本机没有
// tigerAgent.log：列表与内容都从服务端 API 取回（GET /v1/logs、
// GET /v1/logs/{name}，见 docs/server-api.md §1.11），下载由 web-ipc 触发
// 浏览器保存；「清空」走 DELETE /v1/logs（服务端截断正在写入的主日志、
// 删除其它日志文件）。
//
// 与客户端自己的 tigerAgent_debug.log 区分：那个是本机调试日志，这里看的是
// 服务端进程的 slog 输出与 panic 转储。
import { t as _t } from "../i18n.js";
import { invoke } from "./agent/store.js";
import { friendlyError, getErrorMessage } from "./agent/error.js";
import { $input } from "./agent/utils.js";

// 当前列表（fetch_server_logs 的 files），供下载取同名文件
var currentFiles = [];

function el(id) {
  return document.getElementById(id);
}

function setStatus(text) {
  var node = el("settings-server-log-status");
  if (node) node.textContent = text || "";
}

function formatSize(bytes) {
  var n = Number(bytes) || 0;
  if (n >= 1024 * 1024) return (n / (1024 * 1024)).toFixed(1) + " MB";
  if (n >= 1024) return (n / 1024).toFixed(1) + " KB";
  return n + " B";
}

function currentLogName() {
  return $input("settings-server-log-file").value || "";
}

/** 绑定面板内按钮 / 下拉事件（视图每次 mount 都会重建 DOM，需重新绑定） */
export function initServerLogsPanel() {
  if (!el("settings-server-log-file")) return;
  el("settings-server-log-refresh").addEventListener("click", function() {
    refreshServerLogsPanel();
  });
  el("settings-server-log-download").addEventListener("click", downloadServerLog);
  el("settings-server-log-clear").addEventListener("click", function() {
    openConfirm(_t("确定清空服务端日志吗？将清空所有日志内容（含 panic 转储与轮转文件），不可恢复。"), clearServerLogs);
  });
  // 换文件 / 换行数立即重新拉取，避免"看起来切了但内容没变"
  el("settings-server-log-file").addEventListener("change", loadServerLog);
  el("settings-server-log-tail").addEventListener("change", loadServerLog);
}

// 拉取文件列表并立即展示第一个（默认 tigerAgent.log）的内容
/** @returns {Promise<void>} */
export async function refreshServerLogsPanel() {
  var select = $input("settings-server-log-file");
  var pre = el("settings-server-log-content");
  if (!select || !pre) return;
  var previous = select.value;
  setStatus(_t("加载中…"));
  try {
    var list = await invoke("fetch_server_logs");
    currentFiles = (list && list.files) || [];
    el("settings-server-log-dir").textContent = (list && list.dir) || "";

    select.innerHTML = "";
    currentFiles.forEach(function(f) {
      var opt = document.createElement("option");
      opt.value = f.name;
      opt.textContent = f.name + " · " + formatSize(f.size) + " · " + (f.modified || "");
      select.appendChild(opt);
    });

    if (!currentFiles.length) {
      pre.textContent = "";
      setStatus(_t("服务端没有日志文件"));
      return;
    }
    var keep = currentFiles.some(function(f) { return f.name === previous; });
    if (keep) select.value = previous;
    await loadServerLog();
  } catch (e) {
    pre.textContent = "";
    setStatus(friendlyError(e, { prefix: _t("读取服务端日志列表失败: ") }));
    console.error("[settings] 读取服务端日志列表失败:", getErrorMessage(e));
  }
}

async function loadServerLog() {
  var name = currentLogName();
  var pre = el("settings-server-log-content");
  if (!name || !pre) return;
  var tail = parseInt($input("settings-server-log-tail").value, 10);
  if (isNaN(tail) || tail < 0) tail = 1000;
  setStatus(_t("读取中…"));
  try {
    var text = await invoke("fetch_server_log_text", { name: name, tail: tail });
    pre.textContent = text || _t("（日志为空）");
    // 默认停在末尾：排查问题看的是最新的行
    pre.scrollTop = pre.scrollHeight;
    setStatus(_t("已显示") + " " + name);
  } catch (e) {
    pre.textContent = "";
    setStatus(friendlyError(e, { prefix: _t("读取服务端日志失败: ") }));
    console.error("[settings] 读取服务端日志失败:", getErrorMessage(e));
  }
}

async function downloadServerLog() {
  var name = currentLogName();
  if (!name) return;
  setStatus(_t("下载中…"));
  try {
    var path = await invoke("download_server_log", { name: name });
    setStatus(_t("已保存到: ") + path);
  } catch (e) {
    var msg = getErrorMessage(e);
    // 用户主动取消不是错误，只更新状态行（下载端固定返回中文，不能按当前语言 _t 比较）
    if (msg && msg.indexOf("用户取消了保存") >= 0) {
      setStatus("");
      return;
    }
    setStatus(friendlyError(e, { prefix: _t("下载服务端日志失败: ") }));
    console.error("[settings] 下载服务端日志失败:", msg);
  }
}

// 清空服务端全部日志（DELETE /v1/logs）：成功后重新拉列表，保持下拉与内容一致。
async function clearServerLogs() {
  setStatus(_t("清空中…"));
  try {
    var result = await invoke("clear_server_logs");
    var count = ((result && result.truncated) || []).length + ((result && result.removed) || []).length;
    await refreshServerLogsPanel();
    setStatus(_t("已清空服务端日志") + " (" + count + ")");
  } catch (e) {
    setStatus(friendlyError(e, { prefix: _t("清空服务端日志失败: ") }));
    console.error("[settings] 清空服务端日志失败:", getErrorMessage(e));
  }
}

// 视图内确认弹窗：设置视图没有 Agent 视图的 permission-* 样式与消息区，
// 不走 agent/ui.js 的 showConfirm（其提示节点挂在 #agent-msg-area 上）
/** @param {string} message @param {() => void} onOk */
function openConfirm(message, onOk) {
  var host = el("settings-app") || document.body;
  var overlay = document.createElement("div");
  overlay.className = "settings-confirm-overlay";
  var modal = document.createElement("div");
  modal.className = "settings-confirm-modal";
  var text = document.createElement("div");
  text.className = "settings-confirm-text";
  text.textContent = message;
  var actions = document.createElement("div");
  actions.className = "settings-confirm-actions";
  var cancel = document.createElement("button");
  cancel.type = "button";
  cancel.className = "settings-log-btn";
  cancel.textContent = _t("取消");
  var ok = document.createElement("button");
  ok.type = "button";
  ok.className = "settings-log-btn danger";
  ok.textContent = _t("确定");
  actions.appendChild(cancel);
  actions.appendChild(ok);
  modal.appendChild(text);
  modal.appendChild(actions);
  overlay.appendChild(modal);
  host.appendChild(overlay);

  function close() {
    overlay.remove();
  }
  /** @param {KeyboardEvent} ev */
  function onKey(ev) {
    if (ev.key === "Escape") {
      ev.preventDefault();
      close();
    } else if (ev.key === "Enter") {
      ev.preventDefault();
      close();
      onOk();
    }
  }
  cancel.addEventListener("click", close);
  ok.addEventListener("click", function() {
    close();
    onOk();
  });
  overlay.addEventListener("mousedown", function(ev) {
    if (ev.target === overlay) close();
  });
  // 键盘监听到遮罩上：焦点在按钮内会冒泡过来，遮罩随视图卸载后监听一并释放
  overlay.addEventListener("keydown", onKey);
  cancel.focus();
}

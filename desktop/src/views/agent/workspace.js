// 工作区切换 / 选择器 / 自动压缩配置
import { t as _t } from "../../i18n.js";
import { S, invoke, store } from "./store.js";
import { api } from "./api.js";
import { updateContextUsage, exitManualScrollMode, clearErrorNotices, reportError, clearSendSafetyTimer, updateStatusBar, updateSendButton, showConfirm, showNotice } from "./ui.js";
import { getErrorMessage } from "./error.js";
import { $input, modelContextWindow } from "./utils.js";
import { normalizePath } from "../shared/paths.js";
import { log } from "./log.js";
import { renderMessages, renderTodos } from "./render.js";
import { loadConversations, renderConversationList } from "./session.js";
import { loadTools } from "./tools.js";
import { refreshAgentInfo, refreshServerProviders, updateModelDropdown } from "./model.js";
import { resetPermissionState, syncModeToServer } from "./permission.js";
import { reconcilePdfBatching } from "./pdf_batch.js";
import { updateDecisionModeUI } from "./decision_mode.js";

// ===== 会话上下文压缩 =====
// 全局默认开启自动压缩（Compact 模式）：上下文接近上限时服务端自动生成摘要压缩，
// 无需用户手动干预（scope=0 全局配置，幂等，每次初始化确保开启，不提供设置开关）
export async function enableAutoCompact() {
  if (!S.serverInfo || !S.serverInfo.workspace_id) return;
  try {
    await api("POST", "/v1/workspaces/" + S.serverInfo.workspace_id + "/config/compact", {
      scope: 0,
      enabled: true
    });
    console.log("[agent] 自动压缩（Compact 模式）已开启");
  } catch (e) {
    console.warn("[agent] 开启自动压缩失败:", e);
  }
}

// ===== 工作区切换 =====

// 按当前状态池的会话重算标题栏文本（会话列表比 currentConv 新时以列表为准）。
// currentConvId 为空时不动 DOM：此时 loadConversations 会自动选中/新建会话并自行写标题，
// 这里抢先写占位文案会把「新会话」冲掉。
function syncConvTitle() {
  if (!S.currentConvId) return;
  var titleEl = document.getElementById("agent-conv-title");
  if (!titleEl) return;
  var conv = null;
  var list = S.conversations || [];
  for (var i = 0; i < list.length; i++) {
    if (list[i] && list[i].id === S.currentConvId) { conv = list[i]; break; }
  }
  if (!conv) conv = S.currentConv;
  titleEl.textContent = (conv && conv.title) ? conv.title : _t("选择或创建一个会话");
}

// 多 workspace 架构：切换 tab 时保存当前 workspace 状态到状态池，
// 恢复目标 workspace 状态。旧 workspace 的 agent run 在后台继续执行。
export async function switchToWorkspace(wsId, wsPath) {
  if (!wsId) return;
  log.debug("WS", "workspace.switchTo: " + wsId + " path=" + wsPath);

  // 在 setActive 之前判断是否首次访问：
  // store.setActive → registerWorkspace 会创建空快照，之后 S.workspaces[wsId] 永远 truthy
  var isFirstVisit = !store.workspaces.has(wsId);

  // 通知 Rust 后端切换激活 workspace（用于微信路由等）
  try { await invoke("switch_workspace", { workspaceId: wsId }); } catch (_) {}

  // Store 统一处理：保存旧 workspace 状态 + 切换 activeWsId + 恢复目标 workspace
  store.setActive(wsId);
  updateDecisionModeUI();
  S.workspaceInfo = { id: wsId, path: wsPath || "", name: wsPath ? wsPath.split(/[\\/]/).pop() : _t("默认工作区") };
  // 记录 path → wsId 映射，供 remove_workdir / validate_workdirs 清理状态池使用
  if (wsPath) S.wsIdByPath[wsPath] = wsId;

  if (!isFirstVisit) {
    // 恢复已保存的状态（store.setActive 已恢复，但 UI 需手动刷新）
    renderMessages();
    renderTodos(S.currentConv && Array.isArray(S.currentConv.todos) ? S.currentConv.todos : []);
    renderConversationList();
    updateContextUsage();
    updateStatusBar(S.isSending ? "busy" : "ready", wsPath || null, S.contextUsage.used);
    // 标题栏必须按恢复后的会话重算：store 只恢复数据不改 DOM，
    // 不重算会保留上一个工作区的会话标题（切回老工作区时标题栏停留旧工作区的对话记录）
    syncConvTitle();
    // 刷新服务端数据：后台运行可能已更新会话标题、上下文用量、Agent 信息
    loadConversations().then(syncConvTitle);
    refreshAgentInfo();
    loadTools();
  } else {
    // 首次进入该 workspace：初始化
    clearSendSafetyTimer();
    resetPermissionState();
    exitManualScrollMode();
    clearErrorNotices();
    renderMessages();
    renderTodos(S.currentConv && Array.isArray(S.currentConv.todos) ? S.currentConv.todos : []);
    document.getElementById("agent-conv-title").textContent = _t("选择或创建一个会话");

    // 重新初始化 Agent
    try { await api("POST", "/v1/workspaces/" + wsId + "/agent/init"); } catch (_) {}
    await syncModeToServer();
    await enableAutoCompact();
    try {
      var info = await api("GET", "/v1/workspaces/" + wsId + "/agent");
      store.setAgentInfo(wsId, info);
      var ctxLen = modelContextWindow(info && info.model);
      if (ctxLen) {
        store.setContextUsage(wsId, S.contextUsage.used, ctxLen, S.contextUsage.estimated);
      }
    } catch (_) {}
    // SSE 监听是全局的（后端为每个 workspace 独立转发），不需要重新订阅
    // 刷新对话列表
    await loadConversations();
    await loadTools();
    updateContextUsage();
    updateStatusBar("ready", wsPath || null, 0);
    // 首次进入后保存到状态池（store.setActive 已注册，store 方法写入时自动快照）
  }

  // 切回工作区后必须重算工具栏：其它 tab 期间该 workspace 的 run_complete 只更新状态池
  // 不触发 UI 副作用（sse.js 按 active workspace 过滤），「停止」按钮的显隐只由
  // updateSendButton 维护，不在此重算会保留上一个工作区的可见性——表现为任务早已结束
  // 停止按钮仍常驻，或切进正在运行的工作区却没有停止按钮
  updateSendButton();

  // 切回工作区后对账 PDF 批次：其它 tab 期间该 workspace 的 run_complete 不被处理
  // （SSE 事件按 active workspace 过滤），有剩余计划时在此按 is_busy 恢复推进
  reconcilePdfBatching();

  // 刷新云端模型列表：切换 workspace 后目标 workspace 的服务端 ConfigStore 可能过期
  // （在另一个 workspace 添加云端模型时 config/set scope:0 只触发当前 workspace 的 autoReload），
  // 需要重新加载 S.providers（全局 tigerAgent.json，始终最新）、触发目标 workspace 配置重载、
  // 再拉取 /providers 快照并更新模型下拉。
  await refreshProvidersOnSwitch(wsId);

  updateWorkspaceSelector();
  updateDecisionModeUI();
}

// 切换 workspace 后刷新云端模型 provider 列表。
// 1) 从 tigerAgent.json 重新加载 S.providers（全局文件，始终最新）
// 2) 让目标 workspace 的 ConfigStore 重新读盘（只读的 /config/reload）
// 3) 拉取目标 workspace 的 /providers 快照并更新模型下拉
async function refreshProvidersOnSwitch(wsId) {
  try {
    S.providers = await invoke("list_cloud_providers");
  } catch (_) {
    S.providers = [];
  }

  // 目标 workspace 的 ConfigStore 可能未加载最新的全局配置（cloud providers 在
  // 其他 workspace 通过 config/set scope:0 写入全局文件时只触发了那个 workspace 的
  // autoReload）。用 /config/reload 触发一次重读即可——它不写文件。
  // 旧实现回写同一个 api_key 借 config/set 的副作用强制 reload，每次切换都要付
  // 一次配置文件写 + 全量解析（Windows 上还有 flock）。
  try {
    await api("POST", "/v1/workspaces/" + wsId + "/config/reload");
  } catch (e) {
    console.warn("[agent] config/reload 失败，尝试旧版回写触发:", e);
    // 兼容不支持 /config/reload 的旧版服务端：退回幂等 config/set 触发 autoReload。
    // 只能写 `name`：list_cloud_providers 不回传密钥（api_key 恒为空串），
    // SetConfigField 是原样覆盖，写 api_key 会把服务端已保存的密钥清空。
    if (S.providers.length > 0) {
      var trigger = S.providers[0];
      try {
        await api("POST", "/v1/workspaces/" + wsId + "/config/set", {
          scope: 0,
          key: "providers." + trigger.key + ".name",
          value: trigger.name || trigger.key
        });
      } catch (_) {}
    }
  }

  // 重置服务端快照（旧快照属于上一个 workspace），重新拉取目标 workspace 的 provider 列表
  S.serverProviders = [];
  S.serverProvidersLoaded = false;
  await refreshServerProviders();
  updateModelDropdown();
}

// ===== 工作区下拉列表 =====

// 当前下拉是否展开
var dropdownOpen = false;
// 文档级关闭处理函数引用，用于在 closeWorkDirDropdown 时显式移除
var docCloseHandler = null;

// 关闭下拉（点击外部时调用）
export function closeWorkDirDropdown() {
  dropdownOpen = false;
  var dd = document.getElementById("workdir-dropdown");
  if (dd) dd.remove();
  if (docCloseHandler) {
    document.removeEventListener("click", docCloseHandler);
    docCloseHandler = null;
  }
  // 移除 resize 监听（滚动/滚轮不关闭下拉，仅点击外部关闭）
  window.removeEventListener("resize", closeWorkDirDropdown);
}

// 打开/关闭下拉
export async function toggleWorkDirDropdown() {
  if (dropdownOpen) {
    closeWorkDirDropdown();
    return;
  }
  dropdownOpen = true;
  await renderWorkDirDropdown();
}

// 渲染下拉列表
async function renderWorkDirDropdown() {
  var selector = document.getElementById("agent-workspace-selector");
  if (!selector) return;

  // 移除旧的下拉
  var old = document.getElementById("workdir-dropdown");
  if (old) old.remove();

  var dirs = [];
  try {
    dirs = await invoke("get_workdirs");
  } catch (e) {
    console.warn("[agent] 加载工作目录列表失败:", e);
  }

  var dd = document.createElement("div");
  dd.id = "workdir-dropdown";
  dd.className = "workdir-dropdown";

  // 工作目录列表项
  dirs.forEach(function(d) {
    var item = document.createElement("div");
    item.className = "workdir-dropdown-item" + (d.is_default ? " active" : "");
    var marker = d.is_default ? "▸ " : "  ";
    var label = document.createElement("span");
    label.className = "workdir-dropdown-label";
    label.textContent = marker + d.path;
    label.title = d.path;
    label.style.flex = "1";
    label.style.overflow = "hidden";
    label.style.textOverflow = "ellipsis";
    item.appendChild(label);
    item.style.display = "flex";
    item.style.alignItems = "center";
    item.style.gap = "4px";

    // 删除按钮（仅从列表移除，不删除磁盘文件；当前默认目录不可删除）
    if (!d.is_default) {
      var delBtn = document.createElement("span");
      delBtn.textContent = "✕";
      delBtn.className = "workdir-dropdown-del";
      delBtn.title = _t("仅从列表移除（不删除磁盘文件）");
      delBtn.addEventListener("click", function(e) {
        e.stopPropagation();
        // 移除前确认，避免误删工作目录
        showConfirm(_t("确定从列表移除工作目录「") + d.path + _t("」吗？不会删除磁盘上的文件。"), async function() {
          try {
            await invoke("remove_workdir", { path: d.path });
            // 清理该 workspace 的状态池（会话/消息/运行状态），避免残留；
            // 该路径日后重新添加时 store.workspaces.has 为 false 会走首次初始化
            var removedWsId = S.wsIdByPath[d.path];
            if (removedWsId) {
              store.removeWorkspace(removedWsId);
              delete S.wsIdByPath[d.path];
            }
            closeWorkDirDropdown();
          } catch (err) {
            reportError(err, { prefix: _t("移除工作目录失败: ") });
          }
        });
      });
      item.appendChild(delBtn);
    }

    // 点击整行切换（用 classList 判断删除按钮，避免 delBtn 闭包未定义问题）
    item.addEventListener("click", async function(e) {
      if (e.target instanceof Element && e.target.classList.contains("workdir-dropdown-del")) return;
      e.stopPropagation();
      closeWorkDirDropdown();
      if (!d.is_default) {
        await doSwitchWorkDir(d.path);
      }
    });
    dd.appendChild(item);
  });

  // 分隔线（如果列表非空）
  if (dirs.length > 0) {
    var sep = document.createElement("div");
    sep.className = "workdir-dropdown-sep";
    dd.appendChild(sep);
  }

  // 添加工作目录：只填名称，服务端在用户主目录下创建同名文件夹
  var addBtn = document.createElement("div");
  addBtn.className = "workdir-dropdown-item add";
  addBtn.textContent = "＋ " + _t("添加工作目录");
  addBtn.addEventListener("click", function(e) {
    e.stopPropagation();
    closeWorkDirDropdown();
    openWorkdirCreate();
  });
  dd.appendChild(addBtn);

  selector.appendChild(dd);

  // 点击外部关闭（存储引用以便 closeWorkDirDropdown 显式移除）
  docCloseHandler = function() { closeWorkDirDropdown(); };
  setTimeout(function() {
    document.addEventListener("click", docCloseHandler);
    // 窗口 resize 时关闭下拉；滚动/滚轮不关闭（保持展开直到点击外部）
    window.addEventListener("resize", closeWorkDirDropdown);
  }, 0);
}

// 执行工作目录切换：在已运行的 server 上创建新 workspace，成功后切换 tab
async function doSwitchWorkDir(path) {
  try {
    if (!S.serverInfo || !S.serverInfo.workspace_id) {
      reportError(new Error("server not ready"), { prefix: _t("切换工作目录失败: ") });
      return;
    }
    // 通过 Rust 后端创建 workspace（启动独立 SSE 转发）
    var wsInfo = await invoke("create_workspace", { path: path, clientId: S.clientId });
    if (!wsInfo || !wsInfo.workspace_id) {
      reportError(new Error("server returned no workspace id"), { prefix: _t("切换工作目录失败: ") });
      return;
    }
    // 设为默认工作目录
    await invoke("set_default_workdir", { path: path });
    // 切换到新 workspace（保存旧状态，恢复新状态）
    await switchToWorkspace(wsInfo.workspace_id, path);
  } catch (e) {
    reportError(e, { prefix: _t("切换工作目录失败: ") });
  }
}

// ===== 添加工作目录：只填名称，服务端在用户主目录下创建文件夹 =====
// 工作目录属于服务端主机：客户端既看不到也建不了服务端目录，所以弹窗只收一个
// 名称，由 POST /v1/fs/mkdir 在服务端用户主目录下创建同名文件夹，再 add_workdir
// 落盘并切换（接口见 docs/server-api.md §1.9）。不要再接回本机目录选择框或目录
// 浏览：客户端本机路径在服务端通常不存在，添加后会被 validate_workdirs 清掉。
var createBusy = false;

export function openWorkdirCreate() {
  var overlay = document.getElementById("agent-workdir-create-overlay");
  if (!overlay) return;
  var input = $input("workdir-create-name");
  if (input) input.value = "";
  setWorkdirCreateMsg("");
  overlay.classList.add("show");
  if (input) input.focus();
}

export function closeWorkdirCreate() {
  var overlay = document.getElementById("agent-workdir-create-overlay");
  if (overlay) overlay.classList.remove("show");
}

function setWorkdirCreateMsg(text, level) {
  var msg = document.getElementById("workdir-create-msg");
  if (!msg) return;
  msg.textContent = text || "";
  msg.style.color = level === "error" ? "#ff6b6b" : level === "warn" ? "#f0ad4e" : "var(--c-text-2)";
}

// 服务端只接受单段目录名（不能带路径分隔符），这里用同一规则先挡一道
function invalidWorkdirName(name) {
  return !name || name === "." || name === ".." || /[\\/]/.test(name);
}

async function confirmWorkdirCreate() {
  if (createBusy) return;
  var input = $input("workdir-create-name");
  var name = input ? input.value.trim() : "";
  if (invalidWorkdirName(name)) {
    setWorkdirCreateMsg(_t("请输入工作目录名称（不能包含路径分隔符）"), "warn");
    return;
  }
  createBusy = true;
  var okBtn = /** @type {HTMLButtonElement} */ (document.getElementById("workdir-create-confirm"));
  if (okBtn) okBtn.disabled = true;
  setWorkdirCreateMsg(_t("创建中…"));
  try {
    var res = await api("POST", "/v1/fs/mkdir", { name: name });
    var target = res && typeof res.path === "string" ? res.path : "";
    if (!target) throw new Error("server returned no path");
    // 判重：目标目录可能已存在（created=false），或用户重复添加同一目录。
    // 比较用 normalizePath（去尾斜杠、Windows 忽略大小写与分隔符），
    // 命中时留在弹窗里提示，不重复落列表、也不切换。
    var key = normalizePath(target);
    var dirs = await invoke("get_workdirs");
    var exists = (dirs || []).some(function (d) {
      return normalizePath(d.path) === key;
    });
    if (exists) {
      setWorkdirCreateMsg(_t("该工作目录已在列表中: ") + target, "warn");
      return;
    }
    // 先落盘工作目录再关弹窗：写入失败时错误留在弹窗里，避免“弹窗关了、什么都没发生”
    try {
      await invoke("add_workdir", { path: target });
      await doSwitchWorkDir(target);
    } catch (e2) {
      setWorkdirCreateMsg(_t("添加工作目录失败: ") + getErrorMessage(e2), "error");
      return;
    }
    closeWorkdirCreate();
  } catch (e) {
    setWorkdirCreateMsg(_t("创建目录失败: ") + getErrorMessage(e), "error");
  } finally {
    createBusy = false;
    if (okBtn) okBtn.disabled = false;
  }
}

// 视图 mount 时调用一次：弹窗开合与确认
export function initWorkdirCreateUI() {
  var overlay = document.getElementById("agent-workdir-create-overlay");
  if (!overlay) return;
  var closeBtn = document.getElementById("workdir-create-close");
  if (closeBtn) closeBtn.addEventListener("click", closeWorkdirCreate);
  var cancelBtn = document.getElementById("workdir-create-cancel");
  if (cancelBtn) cancelBtn.addEventListener("click", closeWorkdirCreate);
  overlay.addEventListener("click", function(e) {
    if (e.target === overlay) closeWorkdirCreate();
  });
  var input = $input("workdir-create-name");
  if (input) {
    input.addEventListener("keydown", function(e) {
      if (e.key === "Enter") {
        e.preventDefault();
        confirmWorkdirCreate();
      }
    });
  }
  var okBtn = document.getElementById("workdir-create-confirm");
  if (okBtn) okBtn.addEventListener("click", confirmWorkdirCreate);
}

// 启动时验证工作目录列表：以服务端为准（路径属于服务端主机），不存在的目录
// 从列表里移除并弹提示告知，避免用户对着一个服务端不存在的目录继续建工作区。
export async function validateWorkDirs() {
  try {
    var removed = await invoke("validate_workdirs");
    if (!removed || removed.length === 0) return;
    removed.forEach(function(path) {
      // 同步清理已失效目录的状态池条目
      var staleWsId = S.wsIdByPath[path];
      if (staleWsId) {
        store.removeWorkspace(staleWsId);
        delete S.wsIdByPath[path];
      }
      console.warn("[agent] 工作目录不存在，已从配置移除:", path);
    });
    showNotice(_t("以下工作目录在服务端不存在，已从列表移除：") + "\n" + removed.join("\n"), "warn", true);
  } catch (e) {
    console.warn("[agent] 验证工作目录失败:", e);
  }
}

// ===== 工作区展示（可点击切换） =====
export function updateWorkspaceSelector() {
  var nameEl = document.getElementById("agent-workspace-name");
  if (!nameEl) return;

  var name = S.workspaceInfo ? S.workspaceInfo.name || _t("默认工作区") : _t("默认工作区");
  nameEl.textContent = name + " ▾";
  nameEl.title = S.workspaceInfo ? S.workspaceInfo.path || "" : "";
}

import { request, setUnauthorizedHandler, onUnauthorized } from "./http.js";
import * as sessionApi from "./session.js";
import * as events from "./events.js";
import * as prefs from "./prefs.js";
import * as shapes from "./shapes.js";
import * as files from "./files.js";

const CLIENT_KEY = "tiger_web_client_id";
let activeWorkspaceId = "";
let serverInfo = null;

function getClientId() {
  let id = "";
  try { id = sessionStorage.getItem(CLIENT_KEY) || ""; } catch (_) {}
  if (!id) {
    id = crypto.randomUUID ? crypto.randomUUID() : String(Date.now()) + "-" + Math.random().toString(16).slice(2);
    try { sessionStorage.setItem(CLIENT_KEY, id); } catch (_) {}
  }
  return id;
}

function setClientId(id) {
  if (!id) return;
  try { sessionStorage.setItem(CLIENT_KEY, id); } catch (_) {}
}

function getSettings() {
  return request("GET", "/v1/settings");
}

function splitVision(value) {
  const raw = String(value || "").trim();
  const idx = raw.indexOf("/");
  if (idx <= 0 || idx >= raw.length - 1) return null;
  return { provider: raw.slice(0, idx), model: raw.slice(idx + 1) };
}

async function loadSettings() {
  const view = await getSettings();
  const local = prefs.localSettings();
  const vision = view && view.agent_vision_model;
  const browser = view && view.browser;
  return Object.assign({}, local, {
    agent_proxy: view.agent_proxy || { enabled: false, url: "" },
    agent_vision_model: vision && vision.provider && vision.model ? vision.provider + "/" + vision.model : "",
    agent_allow_all_tools: !!(view.options && view.options.bash_allow_all),
    agent_project_memory_sync: !(view.options && view.options.project_memory_sync === false),
    agent_browser_enabled: !!(browser && browser.enabled),
    browser_config: browser || null,
    server: {},
    theme: (function(){ try { return localStorage.getItem("tiger-theme") || ""; } catch(_) { return ""; } })() || (view && view.ui && view.ui.theme) || "",
    language: (function(){ try { return localStorage.getItem("tiger_lang") || ""; } catch(_) { return ""; } })() || (view && view.ui && view.ui.language) || local.language || "",
    launch_params: (view && view.launch_params) || {},
  });
}

async function saveSettings(settings) {
  prefs.saveLocalSettings(settings || {});
  const s = settings || {};
  if (typeof s.theme === "string") { try { localStorage.setItem("tiger-theme", s.theme); } catch (_) {} }
  if (typeof s.language === "string") { try { localStorage.setItem("tiger_lang", s.language); } catch (_) {} }
  if (s.launch_params && typeof s.launch_params === "object" && Object.keys(s.launch_params).length) { await request("PATCH", "/v1/settings", { launch_params: s.launch_params }); }
  const patch = {};
  if (Object.prototype.hasOwnProperty.call(s, "agent_proxy")) patch.agent_proxy = s.agent_proxy;
  if (Object.prototype.hasOwnProperty.call(s, "agent_vision_model")) {
    const vision = splitVision(s.agent_vision_model);
    if (vision) patch.agent_vision_model = vision;
  }
  const options = {};
  if (Object.prototype.hasOwnProperty.call(s, "agent_allow_all_tools")) {
    options.bash_allow_all = s.agent_allow_all_tools === true;
  }
  if (Object.prototype.hasOwnProperty.call(s, "agent_project_memory_sync")) {
    options.project_memory_sync = s.agent_project_memory_sync !== false;
  }
  if (Object.keys(options).length) patch.options = options;
  if (Object.prototype.hasOwnProperty.call(s, "agent_browser_enabled")) {
    // 服务端 browser 为整对象写入：以最近一次快照为底，只改 enabled，
    // 不丢 allowed_hosts / executable 等手工配置。浏览器固定无头运行。
    const browser = Object.assign({}, s.browser_config || {});
    browser.enabled = s.agent_browser_enabled === true;
    patch.browser = browser;
  }
  if (Object.keys(patch).length) await request("POST", "/v1/settings", patch);
}

async function getWorkDirs() {
  try {
    const view = await getSettings();
    return Array.isArray(view.work_directories) ? view.work_directories : [];
  } catch (_) {
    return [];
  }
}

async function setWorkDirs(dirs) {
  await request("POST", "/v1/settings", { work_directories: shapes.normalizeWorkDirList(dirs) });
  return shapes.normalizeWorkDirList(dirs);
}

async function workDirDefault() {
  return shapes.workDirDefault(await getWorkDirs());
}

async function createWorkspace(path, clientId) {
  const cid = clientId || getClientId();
  setClientId(cid);
  const res = await request("POST", "/v1/workspaces", { path: path, client_id: cid });
  const info = {
    host: location.host,
    workspace_id: res.id || "",
    workspace_path: res.path || path,
    client_id: cid,
  };
  return info;
}

async function startAgentServer(args) {
  const cid = (args && args.clientId) || getClientId();
  setClientId(cid);
  const path = await workDirDefault();
  try {
    serverInfo = await createWorkspace(path, cid);
  } catch (e) {
    if (path === ".") throw e;
    let missing = true;
    try {
      const res = await request("POST", "/v1/fs/validate", { paths: [path] });
      const item = res && Array.isArray(res.results) ? res.results[0] : null;
      missing = !item || item.exists !== true || item.is_dir !== true;
    } catch (_) {}
    if (!missing) throw e;
    serverInfo = await createWorkspace(".", cid);
  }
  activeWorkspaceId = serverInfo.workspace_id;
  return serverInfo;
}

async function installSkillFromZip(args) {
  if (!args || !args.file) throw new Error("缺少技能包文件");
  const b64 = await files.readBase64(args.file);
  return request("POST", "/v1/skills/install-zip", {
    zip_base64: b64,
    scope: args.target || "",
    workspace_id: activeWorkspaceId,
    overwrite: args.overwrite === true,
    validate_only: !args.target,
  });
}

async function textGet(path) {
  const res = await fetch(path, {
    credentials: "same-origin",
    headers: { "X-Requested-With": "tigerAgent-web" },
  });
  if (res.status === 401) onUnauthorized();
  const text = await res.text();
  if (!res.ok) throw new Error("HTTP " + res.status + " GET " + path + ": " + text);
  return text;
}

async function invoke(command, args) {
  const a = args || {};
  switch (command) {
    case "agent_http_request":
      return request(a.method, a.path, a.body);
    case "get_system_info":
      return request("GET", "/v1/system/info");
    case "get_server_version":
      return (await request("GET", "/v1/version")).version || "";
    case "get_app_version":
      return (await request("GET", "/v1/version")).version || "";
    case "load_settings":
      return loadSettings();
    case "save_settings":
      return saveSettings(a.settings || {});
    case "apply_server_settings":
      return request("POST", "/v1/settings", a.patch || {});
    case "get_server_settings":
      return getSettings();
    case "get_agent_workdir":
      return workDirDefault();
    case "set_agent_workdir": {
      const dirs = await getWorkDirs();
      if (!dirs.some(function (d) { return d.path === a.path; })) dirs.push({ path: a.path, is_default: true });
      dirs.forEach(function (d) { d.is_default = d.path === a.path; });
      return setWorkDirs(dirs);
    }
    case "get_workdirs":
      return getWorkDirs();
    case "add_workdir": {
      const dirs = await getWorkDirs();
      if (!dirs.some(function (d) { return d.path === a.path; })) {
        dirs.push({ path: a.path, is_default: dirs.length === 0 });
      }
      return setWorkDirs(dirs);
    }
    case "remove_workdir": {
      const dirs = (await getWorkDirs()).filter(function (d) { return d.path !== a.path; });
      return setWorkDirs(dirs);
    }
    case "set_default_workdir": {
      const dirs = await getWorkDirs();
      dirs.forEach(function (d) { d.is_default = d.path === a.path; });
      return setWorkDirs(dirs);
    }
    case "validate_workdirs": {
      const dirs = await getWorkDirs();
      if (!dirs.length) return [];
      const res = await request("POST", "/v1/fs/validate", { paths: dirs.map(function (d) { return d.path; }) });
      const missing = [];
      (res.results || []).forEach(function (r) {
        if (!r.exists || !r.is_dir) missing.push(r.path);
      });
      if (missing.length) {
        const kept = dirs.filter(function (d) { return missing.indexOf(d.path) === -1; });
        await setWorkDirs(kept);
      }
      return missing;
    }
    case "list_cloud_providers":
      return shapes.cloudProvidersFromSettings(await getSettings());
    case "add_cloud_provider": {
      const built = shapes.providerPayload(a.input || {});
      const providers = {};
      providers[built.key] = built.provider;
      await request("POST", "/v1/settings", { providers: providers });
      return { key: built.key, success: true };
    }
    case "update_cloud_provider": {
      const built = shapes.providerPayload(a.input || {});
      const providers = {};
      providers[a.key || built.key] = built.provider;
      await request("POST", "/v1/settings", { providers: providers });
      return { key: a.key || built.key, success: true };
    }
    case "delete_cloud_provider":
      await request("POST", "/v1/settings", { remove_providers: [a.key] });
      return { key: a.key, success: true };
    case "probe_models_endpoint": {
      const res = await request("POST", "/v1/providers/probe-models", { base_url: a.baseUrl, api_key: a.apiKey || "" });
      return res.models || [];
    }
    case "list_mcp_servers":
      return shapes.mcpServersFromSettings(await getSettings());
    case "add_mcp_server": {
      const v = shapes.validateMCPInput(a.input || {});
      const mcp = {};
      mcp[v.name] = shapes.mcpConfigValue(a.input || {}, v.kind);
      await request("POST", "/v1/settings", { mcp: mcp });
      return { name: v.name, success: true };
    }
    case "update_mcp_server": {
      const v = shapes.validateMCPInput(a.input || {});
      const mcp = {};
      mcp[v.name] = shapes.mcpConfigValue(a.input || {}, v.kind);
      const patch = { mcp: mcp };
      if (a.originalName && a.originalName !== v.name) patch.remove_mcp = [a.originalName];
      await request("POST", "/v1/settings", patch);
      return { name: v.name, success: true };
    }
    case "delete_mcp_server":
      await request("POST", "/v1/settings", { remove_mcp: [a.name] });
      return { name: a.name, success: true };
    case "start_agent_server":
      return startAgentServer(a);
    case "create_workspace": {
      const info = await createWorkspace(a.path, a.clientId || getClientId());
      events.subscribeWorkspace(info.workspace_id, info.client_id, onUnauthorized);
      return info;
    }
    case "switch_workspace":
      activeWorkspaceId = a.workspaceId || a.workspace_id || activeWorkspaceId;
      return null;
    case "stop_workspace_session":
      events.closeWorkspace(a.workspaceId || a.workspace_id || "");
      return null;
    case "agent_subscribe_events":
      await events.subscribeWorkspace(a.workspaceId, a.clientId || getClientId(), onUnauthorized);
      return null;
    case "stop_agent_server":
      events.closeAll();
      try { await request("DELETE", "/v1/clients/" + encodeURIComponent(getClientId())); } catch (_) {}
      activeWorkspaceId = "";
      serverInfo = null;
      return null;
    case "get_agent_server_status":
      return { running: !!activeWorkspaceId, workspace_id: activeWorkspaceId };
    case "download_workspace_file":
      return files.downloadWorkspaceFile(a.workspaceId, a.path);
    case "upload_workspace_files": {
      const picked = await files.pickFiles("", true);
      if (!picked.length) throw new Error("取消");
      const out = [];
      for (let i = 0; i < picked.length; i++) {
        events.emit("workspace-upload-progress", {
          state: "uploading", workspace_id: a.workspaceId, dir: a.dir || "",
          name: picked[i].name, index: i + 1, count: picked.length, received: 0, total: picked[i].size,
        });
        try {
          const res = await files.uploadFile(a.workspaceId, a.dir || "", picked[i], i + 1, picked.length, function (p) {
            events.emit("workspace-upload-progress", Object.assign({
              state: "uploading", workspace_id: a.workspaceId, dir: a.dir || "", count: picked.length,
            }, p));
          });
          out.push(res);
        } catch (e) {
          events.emit("workspace-upload-progress", { state: "error", message: String(e && e.message || e) });
          throw e;
        }
      }
      events.emit("workspace-upload-progress", { state: "done" });
      return out;
    }
    case "read_attachment_file":
      throw new Error("Web 模式不支持本机文件路径附件");
    case "is_directory":
      return false;
    case "read_clipboard_files":
      return [];
    case "clipboard_read_text":
      return navigator.clipboard.readText();
    case "clipboard_write_text":
      return navigator.clipboard.writeText(a.text || "");
    case "fetch_skill_store":
      return request("GET", "/v1/skills/store");
    case "install_skill":
      return request("POST", "/v1/skills/install", {
        url: a.skillUrl, name: a.skillName, scope: a.target || "",
        workspace_id: activeWorkspaceId, overwrite: a.overwrite === true,
      });
    case "install_skill_from_zip":
      return installSkillFromZip(a);
    case "uninstall_skill":
      return request("POST", "/v1/skills/uninstall", {
        name: a.skillName || a.name, scope: a.target || "", workspace_id: activeWorkspaceId,
      });
    case "list_installed_skills": {
      let path = "/v1/skills/installed?workspace_id=" + encodeURIComponent(activeWorkspaceId);
      if (a.target) path += "&scope=" + encodeURIComponent(a.target);
      return request("GET", path);
    }
    case "fetch_server_logs":
      return request("GET", "/v1/logs");
    case "fetch_server_log_text": {
      let path = "/v1/logs/" + encodeURIComponent(a.name);
      if (a.tail) path += "?tail=" + encodeURIComponent(String(a.tail));
      return textGet(path);
    }
    case "download_server_log": {
      const res = await fetch("/v1/logs/" + encodeURIComponent(a.name) + "?download=1", { credentials: "same-origin" });
      if (res.status === 401) onUnauthorized();
      if (!res.ok) throw new Error("HTTP " + res.status + " GET /v1/logs/" + a.name);
      const blob = await res.blob();
      return files.downloadBlob(a.name, blob);
    }
    case "clear_server_logs":
      return request("DELETE", "/v1/logs");
    case "agent_debug_log":
      console.debug(a.line || "");
      return null;
    case "set_debug_logging":
    case "open_debug_log_dir":
    case "ensure_server_target":
      return null;
    case "get_platform_os":
      return navigator.platform || "";
    case "get_platform_arch":
      return "";

    case "ensure_agent_server":
      await request("GET", "/v1/version");
      return { host: location.host, client_id: getClientId() };
    case "check_adm_agent":
      return { exists: true };
    case "agent_debug_log_batch":
      (Array.isArray(a.entries) ? a.entries : []).forEach(function (en) { console.debug("[ui]", en); });
      return null;
    case "read_project_memory": {
      var memWs = a.workspaceId || activeWorkspaceId;
      if (!memWs) return [];
      var mem = await request("GET", "/v1/workspaces/" + encodeURIComponent(memWs) + "/project-memory");
      return Array.isArray(mem) ? mem : [];
    }
    case "update_project_memory": {
      var memWs2 = a.workspaceId || activeWorkspaceId;
      if (!memWs2) return [];
      var savedMem = await request("POST", "/v1/workspaces/" + encodeURIComponent(memWs2) + "/project-memory", { anchors: a.anchors || [] });
      return Array.isArray(savedMem) ? savedMem : [];
    }
    case "check_git_repo": {
      if (!activeWorkspaceId) return null;
      var gi = await request("GET", "/v1/workspaces/" + encodeURIComponent(activeWorkspaceId) + "/git-info");
      return gi;
    }
    case "save_attachment_file":
      throw new Error("Web 模式不支持本机文件落盘，请直接作为附件发送");
    case "get_ilink_status":
      return { bound: false, state: "stopped", follow: false };
    case "set_ilink_follow":
    case "set_ilink_current_session":
    case "open_desktop_log_dir":
    case "open_server_log_dir":
    case "open_skill_dir":
    case "pick_workdir_folder":
      return null;
    case "clear_all_logs":
      try { await request("DELETE", "/v1/logs"); } catch (_) {}
      return null;
    case "get_tauri_version":
    case "get_llamacpp_version":
      return "";
    case "get_adm_agent_version":
      return (await request("GET", "/v1/version")).version || "";
    case "check_update":
      return { has_update: false };
    default:
      throw new Error("未实现的命令: " + command);
  }
}

export async function logout() {
  events.closeAll();
  try { await request("DELETE", "/v1/clients/" + encodeURIComponent(getClientId())); } catch (_) {}
  try { await sessionApi.logout(); } catch (_) {}
  try { sessionStorage.removeItem(CLIENT_KEY); } catch (_) {}
  activeWorkspaceId = "";
  serverInfo = null;
}

export function installWebIpc() {
  setUnauthorizedHandler(function () {
    if (window.__agent_web && typeof window.__agent_web.showLogin === "function") {
      window.__agent_web.showLogin();
    }
  });
  window.__agent_invoke = invoke;
  window.__agent_listen = events.listen;
  window.__agent_web = {
    session: sessionApi,
    login: sessionApi.login,
    logout: logout,
    getClientId: getClientId,
    showLogin: function () {},
    onUnauthorized: onUnauthorized,
  };
}

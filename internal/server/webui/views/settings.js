// @ts-nocheck -- 历史视图暂未类型化（jsconfig checkJs 全局开启，新代码请勿加此标记）
import { t as _t, setLanguage, getLanguage } from "../i18n.js";
import { friendlyError } from "./agent/error.js";
import { initServerLogsPanel, refreshServerLogsPanel } from "./settings_logs.js";
const template = `
<style>
  /* 样式隔离约定：选择器限定在本视图容器内（id/class 带 settings- 前缀），
     全局 reset（*）与 body 样式由 index.html 壳层统一提供，视图内不得重复定义 */

  #settings-app { display: flex; flex-direction: column; height: 100%; }

  #settings-header {
    display: flex;
    align-items: center;
    padding: 10px 16px;
    background: var(--c-panel-2);
    border-bottom: 1px solid var(--c-border-soft);
    flex-shrink: 0;
    gap: 12px;
  }

  .back-btn {
    background: var(--c-overlay);
    border: none;
    color: var(--c-text);
    padding: 6px 14px;
    border-radius: 6px;
    cursor: pointer;
    font-size: 13px;
    transition: background 0.2s;
  }
  .back-btn:hover { background: var(--c-overlay-strong); }

  #settings-header .title { font-size: 16px; font-weight: 600; color: var(--c-text-hi); }

  #settings-layout { display: flex; flex: 1; overflow: hidden; }

  #settings-nav {
    width: 180px;
    background: var(--c-panel);
    border-right: 1px solid var(--c-border-soft);
    padding: 12px 0;
    flex-shrink: 0;
    overflow-y: auto;
  }

  .nav-item {
    padding: 10px 20px;
    cursor: pointer;
    font-size: 14px;
    color: var(--c-text-2);
    transition: all 0.2s;
    border-left: 3px solid transparent;
  }
  .nav-item:hover { background: rgba(var(--c-accent-rgb), 0.08); color: var(--c-text); }
  .nav-item.active {
    background: rgba(var(--c-accent-rgb), 0.12);
    color: var(--c-accent);
    border-left-color: var(--c-accent);
    font-weight: 500;
  }

  #settings-content { flex: 1; overflow-y: auto; padding: 20px 24px; }

  .panel { display: none; }
  .panel.active { display: block; }

  .panel-title {
    font-size: 16px;
    font-weight: 600;
    color: var(--c-text-hi);
    margin-bottom: 20px;
    display: flex;
    align-items: center;
    gap: 8px;
  }
  .panel-title::before {
    content: "";
    display: inline-block;
    width: 4px;
    height: 16px;
    background: var(--c-accent);
    border-radius: 2px;
  }

  .param-group { margin-bottom: 24px; }

  .param-group-title {
    font-size: 13px;
    font-weight: 600;
    color: var(--c-accent);
    text-transform: uppercase;
    letter-spacing: 0.5px;
    margin-bottom: 12px;
    padding-bottom: 6px;
    border-bottom: 1px solid var(--c-border);
  }

  .param-row { display: flex; align-items: center; margin-bottom: 10px; gap: 12px; }

  .param-label { width: 160px; font-size: 13px; color: var(--c-text-2); flex-shrink: 0; }
  .param-label .param-key { font-size: 11px; color: var(--c-text-4); margin-top: 2px; }

  .param-input { flex: 1; max-width: 300px; }
  .param-input input, .param-input select {
    width: 100%;
    padding: 7px 12px;
    background: var(--c-panel-2);
    border: 1px solid var(--c-border);
    border-radius: 6px;
    color: var(--c-text);
    font-size: 13px;
    outline: none;
    transition: border-color 0.2s;
  }
  .param-input input:focus, .param-input select:focus { border-color: var(--c-accent); }
  .param-input select { cursor: pointer; }
  .param-input select option { background: var(--c-panel-2); color: var(--c-text); }
  .param-input .checkbox-wrap { display: flex; align-items: center; gap: 8px; }
  .param-input input[type="checkbox"] { width: 16px; height: 16px; cursor: pointer; accent-color: var(--c-accent); }

  .param-desc { font-size: 11px; color: var(--c-text-4); margin-top: 2px; }

  /* ===== 主题卡片 ===== */
  .theme-grid { display: grid; grid-template-columns: repeat(auto-fill, minmax(150px, 1fr)); gap: 12px; max-width: 660px; }
  .theme-card {
    border: 2px solid var(--c-border);
    border-radius: 10px;
    padding: 10px;
    cursor: pointer;
    background: var(--c-panel);
    transition: border-color 0.2s, transform 0.1s;
  }
  .theme-card:hover { border-color: var(--c-accent); transform: translateY(-2px); }
  .theme-card.active { border-color: var(--c-accent); box-shadow: 0 0 0 1px var(--c-accent); }
  .theme-card .theme-preview { display: flex; height: 46px; border-radius: 6px; overflow: hidden; border: 1px solid var(--c-border-soft); }
  .theme-card .theme-preview span { flex: 1; }
  .theme-card .theme-name { font-size: 13px; color: var(--c-text); margin-top: 8px; display: flex; align-items: center; gap: 6px; }
  .theme-card .theme-check { color: var(--c-accent); font-weight: 700; visibility: hidden; }
  .theme-card.active .theme-check { visibility: visible; }

  .version-table { width: 100%; max-width: 500px; }
  .version-table tr { border-bottom: 1px solid var(--c-border-soft); }
  .version-table td { padding: 12px 0; font-size: 14px; }
  .version-table td:first-child { color: var(--c-text-2); width: 140px; }
  .version-table td:last-child { color: var(--c-text); font-weight: 500; }

  .about-content { max-width: 500px; }
  .about-content h3 { font-size: 20px; color: var(--c-text-hi); margin-bottom: 8px; }
  .about-content .about-subtitle { font-size: 13px; color: var(--c-accent); margin-bottom: 20px; }
  .about-content p { font-size: 14px; color: var(--c-text-2); line-height: 1.8; margin-bottom: 12px; }
  .about-content a { color: var(--c-accent); text-decoration: none; }
  .about-content a:hover { text-decoration: underline; }

  .save-toast {
    position: fixed;
    top: 20px;
    right: 20px;
    background: #2e7d32;
    color: #fff;
    padding: 12px 20px;
    border-radius: 8px;
    font-size: 13px;
    z-index: 1000;
    animation: slideIn 0.3s ease;
  }

  .error-toast {
    position: fixed;
    top: 20px;
    right: 20px;
    background: #c62828;
    color: #fff;
    padding: 12px 20px;
    border-radius: 8px;
    font-size: 13px;
    z-index: 1000;
    animation: slideIn 0.3s ease;
  }

  @keyframes slideIn {
    from { transform: translateX(100%); opacity: 0; }
    to { transform: translateX(0); opacity: 1; }
  }

  /* 服务端配置引导 / 检测结果 */
  .server-guide-block { margin-bottom: 16px; padding: 12px 14px; background: var(--c-panel-2); border: 1px solid var(--c-border); border-radius: 8px; }
  .server-guide-title { font-size: 13px; font-weight: 600; color: var(--c-text); margin-bottom: 8px; }
  .server-guide { margin: 0; padding-left: 20px; font-size: 12px; color: var(--c-text-3); line-height: 1.9; }
  .server-guide li { margin-bottom: 2px; }
  .server-guide code { font-family: Consolas, Monaco, monospace; font-size: 12px; color: var(--c-text); background: var(--c-overlay); padding: 1px 5px; border-radius: 4px; word-break: break-all; }
  .server-health-line { white-space: pre-line; line-height: 1.8; font-size: 12px; word-break: break-all; }

  /* ===== 服务端日志 ===== */
  .settings-log-toolbar { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; margin-bottom: 10px; }
  .settings-log-toolbar select {
    padding: 6px 10px;
    background: var(--c-panel-2);
    border: 1px solid var(--c-border);
    border-radius: 6px;
    color: var(--c-text);
    font-size: 13px;
    outline: none;
  }
  .settings-log-toolbar select:focus { border-color: var(--c-accent); }
  .settings-log-btn {
    padding: 6px 14px;
    background: var(--c-overlay);
    border: 1px solid var(--c-border);
    border-radius: 6px;
    color: var(--c-text);
    font-size: 13px;
    cursor: pointer;
  }
  .settings-log-btn:hover { background: var(--c-overlay-strong); }
  .settings-log-btn.danger { color: #ff6b6b; }
  .settings-log-status { font-size: 12px; color: var(--c-text-3); }
  .settings-log-dir { font-size: 11px; color: var(--c-text-4); word-break: break-all; margin-bottom: 6px; }
  /* 等宽正文，保留原始换行并可滚动（10MB 级日志也不撑破布局） */
  .settings-log-content {
    margin: 0;
    padding: 10px 12px;
    height: min(58vh, 520px);
    overflow: auto;
    background: var(--c-bg);
    border: 1px solid var(--c-border);
    border-radius: 6px;
    font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace;
    font-size: 11.5px;
    line-height: 1.5;
    color: var(--c-text-2);
    white-space: pre-wrap;
    word-break: break-all;
  }

  .settings-confirm-overlay {
    position: fixed;
    inset: 0;
    z-index: 10000;
    display: flex;
    align-items: center;
    justify-content: center;
    background: rgba(0, 0, 0, 0.55);
  }
  .settings-confirm-modal {
    width: min(440px, 92vw);
    padding: 18px 20px;
    background: var(--c-panel);
    border: 1px solid var(--c-border);
    border-radius: 10px;
    box-shadow: 0 12px 40px rgba(0, 0, 0, 0.45);
    color: var(--c-text);
  }
  .settings-confirm-text { font-size: 13px; line-height: 1.7; color: var(--c-text-2); white-space: pre-wrap; }
  .settings-confirm-actions { display: flex; justify-content: flex-end; gap: 10px; margin-top: 16px; }
</style>
<div id="settings-app">
  <div id="settings-header">
    <button class="back-btn" id="back-btn">&#8592; ${_t("返回")}</button>
    <span class="title">${_t("设置")}</span>
  </div>
  <div id="settings-layout">
    <nav id="settings-nav">
      <div class="nav-item active" data-panel="appearance" id="nav-appearance">${_t("外观主题")}</div>
      <div class="nav-item" data-panel="proxy" id="nav-proxy">${_t("网络代理")}</div>
      <div class="nav-item" data-panel="logs" id="nav-logs">${_t("服务端日志")}</div>
      <div class="nav-item" data-panel="server" id="nav-server">${_t("账户 / 会话")}</div>
      <div class="nav-item" data-panel="version" id="nav-version">${_t("系统版本号")}</div>
      <div class="nav-item" data-panel="about" id="nav-about">${_t("关于")}</div>
    </nav>
    <div id="settings-content">
      <div id="panel-appearance" class="panel active">
        <div class="panel-title">${_t("外观主题")}</div>
        <div class="param-group">
          <div class="param-group-title">${_t("语言 / Language")}</div>
          <div class="param-row">
            <div class="param-label">${_t("界面语言")}<div class="param-key">language</div></div>
            <div class="param-input">
              <select id="ui-lang-select">
                <option value="zh">中文</option>
                <option value="en">English</option>
              </select>
              <div class="param-desc">${_t("切换后立即生效")}</div>
            </div>
          </div>
          <div class="param-group-title">${_t("主题配色")}</div>
          <div class="param-desc" style="margin-bottom:14px;">${_t("选择界面配色，风格参考主流 VS Code 主题，点击即可一键切换（立即生效）")}</div>
          <div id="theme-grid" class="theme-grid"></div>
        </div>
      </div>

      <div id="panel-proxy" class="panel">
        <div class="panel-title">${_t("网络代理")}</div>
        <div class="param-group">
          <div class="param-group-title">${_t("代理设置")}</div>
          <div class="param-row">
                        <div class="param-label">${_t("启用代理")}<div class="param-key">agent_proxy.enabled</div></div>
            <div class="param-input">
              <div class="checkbox-wrap"><input type="checkbox" id="proxy_enabled"><span>${_t("为服务端的 Agent 请求启用代理")}</span></div>
              <div class="param-desc">${_t("代理在服务端主机上生效，作用于 Agent 的 LLM 请求与网络工具")}</div>
            </div>
          </div>
          <div class="param-row">
            <div class="param-label">${_t("代理地址")}<div class="param-key">agent_proxy.url</div></div>
            <div class="param-input">
              <input type="text" id="proxy_url" placeholder="http://127.0.0.1:7890" style="max-width:400px;">
              <div class="param-desc">${_t("支持 http / https / socks5 协议，如 http://127.0.0.1:7890；地址以服务端主机为准（127.0.0.1 = 服务端本机）")}</div>
            </div>
          </div>
        </div>
      </div>

      <div id="panel-logs" class="panel">
        <div class="panel-title">${_t("服务端日志")}</div>
        <div class="param-group">
          <div class="param-desc" style="margin-bottom:12px;">${_t("服务端日志（tigerAgent.log / tigerAgent-panic.log）在服务端主机上，本机可能没有该文件：通过 HTTP API 按行数查看、整文件下载，也可直接清空")}</div>
          <div class="settings-log-toolbar">
            <select id="settings-server-log-file" style="min-width:240px;max-width:420px;"></select>
            <select id="settings-server-log-tail">
              <option value="200">${_t("最后 200 行")}</option>
              <option value="1000" selected>${_t("最后 1000 行")}</option>
              <option value="5000">${_t("最后 5000 行")}</option>
              <option value="0">${_t("整个文件")}</option>
            </select>
            <button type="button" class="settings-log-btn" id="settings-server-log-refresh">${_t("刷新")}</button>
            <button type="button" class="settings-log-btn" id="settings-server-log-download">${_t("下载")}</button>
            <button type="button" class="settings-log-btn danger" id="settings-server-log-clear">${_t("清空")}</button>
            <span class="settings-log-status" id="settings-server-log-status"></span>
          </div>
          <div class="settings-log-dir" id="settings-server-log-dir"></div>
          <pre class="settings-log-content" id="settings-server-log-content"></pre>
        </div>
      </div>

      <div id="panel-server" class="panel">
        <div class="panel-title">${_t("账户 / 会话")}</div>
        <div class="param-group">
          <div class="param-row"><div class="param-label">${_t("当前地址")}</div><div class="param-input"><span id="web-account-address"></span></div></div>
          <div class="param-row"><div class="param-label">${_t("token")}</div><div class="param-input"><span id="web-account-token"></span></div></div>
          <div class="param-row"><div class="param-label">${_t("过期时间")}</div><div class="param-input"><span id="web-account-expires"></span></div></div>
          <div class="param-row"><div class="param-label"></div><div class="param-input"><button id="web-logout-btn" style="background:var(--c-accent);color:#fff;border:none;padding:8px 20px;border-radius:8px;font-size:13px;cursor:pointer;">${_t("退出登录")}</button></div></div>
          <div class="param-desc">${_t("服务端以 HTTP 提供 Web UI；token 只保存在 HttpOnly cookie 中，退出登录或会话过期后需要重新输入。")}</div>
        </div>
      </div>

      <div id="panel-version" class="panel">
        <div class="panel-title">${_t("系统版本号")}</div>
        <table class="version-table">
          <tr><td>${_t("Web UI 构建")}</td><td id="v-tiger">${_t("检测中...")}</td></tr>
          <tr><td>${_t("服务端版本")}</td><td id="v-agent">${_t("检测中...")}</td></tr>
          <tr><td>${_t("操作系统")}</td><td id="v-os">${_t("检测中...")}</td></tr>
        </table>
      </div>

      <div id="panel-about" class="panel">
        <div class="panel-title">${_t("关于")}</div>
        <div class="about-content">
          <h3>Tiger</h3>
          <div class="about-subtitle">Tiger Agent</div>
          <p>${_t("Tiger 是一个面向智能体（Agent）工作流的桌面客户端，内置 Agent，接入云端模型即可完成编码与自动化任务。")}</p>
          <p>${_t("如需定制服务 联系方式：微信: litai686")}</p>
          <p>${_t("项目官网：")}<a href="https://adm.tuduoduo.top/" target="_blank">https://adm.tuduoduo.top/</a></p>
        </div>
      </div>
    </div>
  </div>
</div>

`;

const invoke = () => window.__agent_invoke;

// HTML 转义：远端 update.json 下发的版本号 / 地址会拼进弹窗 innerHTML，需真实转义防注入
function escHtml(s) {
  if (s == null) return "";
  return String(s).replace(/&/g, "&amp;").replace(/</g, "&lt;").replace(/>/g, "&gt;").replace(/"/g, "&quot;").replace(/'/g, "&#39;");
}

function switchPanel(panelId) {
  console.log("[settings] 切换面板:", panelId);
  document.querySelectorAll(".nav-item").forEach((el) => el.classList.remove("active"));
  document.querySelectorAll(".panel").forEach((el) => el.classList.remove("active"));
  document.querySelector('[data-panel="' + panelId + '"]').classList.add("active");
  document.getElementById("panel-" + panelId).classList.add("active");
  // 服务端日志按需拉取：每次切到该面板都刷新一次列表与内容
  if (panelId === "logs") refreshServerLogsPanel();
}

function showToast(message, isError) {
  const existing = document.querySelector(".save-toast, .error-toast");
  if (existing) existing.remove();
  const toast = document.createElement("div");
  toast.className = isError ? "error-toast" : "save-toast";
  toast.textContent = message;
  document.body.appendChild(toast);
  setTimeout(() => toast.remove(), 3000);
}

async function saveProxy() {
  const proxy = {
    enabled: document.getElementById("proxy_enabled").checked,
    url: document.getElementById("proxy_url").value.trim(),
  };
  if (proxy.enabled) {
    if (!proxy.url) {
      showToast(_t("启用代理时请填写代理地址"), true);
      return;
    }
    if (!/^(https?|socks5):\/\//i.test(proxy.url)) {
      showToast(_t("代理地址需以 http://、https:// 或 socks5:// 开头"), true);
      return;
    }
  }
  try {
    let s = await invoke()("load_settings");
    s.agent_proxy = proxy;
    await invoke()("save_settings", { settings: s });
    // 代理必须落到服务端主机上：远程部署时本机文件对服务端不可见。
    // 这里显式等待服务端确认，失败直接把原因显示给用户（不再静默）。
    await invoke()("apply_server_settings", { patch: { agent_proxy: proxy } });
    showToast(_t("代理已应用到服务端"));
  } catch (e) {
    console.error("[settings] 保存代理设置失败:", e);
    showToast(friendlyError(e, { prefix: "保存失败: " }), true);
  }
}

function setupProxyPanel() {
  var ids = ["proxy_enabled", "proxy_url"];
  for (var i = 0; i < ids.length; i++) {
    var el = document.getElementById(ids[i]);
    if (el) el.addEventListener("change", saveProxy);
  }
}

// ===== 账户 / 会话 =====
// 页面已通过 token 登录，这里只展示当前会话信息与退出登录。

async function loadServerConnection() {
  try {
    const session = await window.__agent_web.session.get();
    const address = document.getElementById("web-account-address");
    const token = document.getElementById("web-account-token");
    const expires = document.getElementById("web-account-expires");
    if (address) address.textContent = location.host;
    if (token) token.textContent = session && session.token_name ? session.token_name : "-";
    if (expires) expires.textContent = session && session.expires_at ? new Date(session.expires_at).toLocaleString() : "-";
  } catch (e) {
    console.error("[settings] 加载账户信息失败:", e);
  }
}

function setupServerPanel() {
  var logoutBtn = document.getElementById("web-logout-btn");
  if (logoutBtn) {
    logoutBtn.addEventListener("click", async function () {
      try {
        await window.__agent_web.logout();
      } catch (e) {
        console.error("[settings] 退出登录失败:", e);
      }
      location.reload();
    });
  }
}

async function loadVersionInfo() {
  const webEl = document.getElementById("v-tiger");
  if (webEl) webEl.textContent = "web";
  try {
    const serverVersion = await invoke()("get_server_version");
    document.getElementById("v-agent").textContent = serverVersion || _t("未连接");
  } catch (e) {
    document.getElementById("v-agent").textContent = _t("未连接");
  }
  const platform = navigator.platform || navigator.userAgent;
  let osName = _t("未知");
  if (platform.includes("Win")) osName = "Windows";
  else if (platform.includes("Mac")) osName = "macOS";
  else if (platform.includes("Linux")) osName = "Linux";
  document.getElementById("v-os").textContent = osName;
}

function goBack() { location.hash = "#/agent"; }

// ===== 外观主题 =====

function renderThemeGrid() {
  const grid = document.getElementById("theme-grid");
  if (!grid) return;
  const themes = window.__AGENT_THEMES || [];
  const current = (typeof window.getTheme === "function" ? window.getTheme() : "default");
  grid.innerHTML = themes.map(function (t) {
    const active = t.id === current ? " active" : "";
    const sw = (t.colors || []).map(function (c) {
      return '<span style="background:' + escHtml(c) + ';"></span>';
    }).join("");
    return '<div class="theme-card' + active + '" data-theme-id="' + escHtml(t.id) + '">' +
             '<div class="theme-preview">' + sw + '</div>' +
             '<div class="theme-name"><span class="theme-check">\u2714</span>' + escHtml(_t(t.name)) + '</div>' +
           '</div>';
  }).join("");
  grid.querySelectorAll(".theme-card").forEach(function (card) {
    card.addEventListener("click", function () {
      const id = card.dataset.themeId;
      if (typeof window.applyTheme === "function") window.applyTheme(id);
      grid.querySelectorAll(".theme-card").forEach(function (c) { c.classList.remove("active"); });
      card.classList.add("active");
      showToast(_t("已切换主题"));
    });
  });
}

export default {
  template,
  mount(root, params) {
    console.log("[settings] mount()");
    root.innerHTML = template;

    // 禁用页面右键（屏蔽浏览器默认菜单）
    ["settings-app"].forEach(function(id) {
      var el = document.getElementById(id);
      if (el) el.addEventListener("contextmenu", function(e) { e.preventDefault(); });
    });

    document.getElementById("back-btn").addEventListener("click", goBack);
    document.querySelectorAll(".nav-item").forEach(function(el) {
      el.addEventListener("click", function() { switchPanel(el.dataset.panel); });
    });
    initServerLogsPanel();
    // 路由参数 ?panel=xxx：支持直接落到指定设置面板
    const initialPanel = (params && params.panel && document.getElementById("panel-" + params.panel))
      ? params.panel
      : "appearance";
    switchPanel(initialPanel);

    // 语言切换：保存到 Settings.language + localStorage，并立即重建当前视图生效
    const langSelect = document.getElementById("ui-lang-select");
    if (langSelect) {
      langSelect.value = getLanguage();
      langSelect.addEventListener("change", async function () {
        const lang = this.value;
        try {
          let current = {};
          try { current = await invoke()("load_settings"); } catch (_) {}
          await invoke()("save_settings", Object.assign({}, current, { language: lang }));
        } catch (_) {}
        setLanguage(lang);
        location.reload();
      });
    }

    setupProxyPanel();
    setupServerPanel();
    renderThemeGrid();

    (async function() {
      try {
        const settings = await invoke()("load_settings");
        console.log("[settings] 加载设置成功, keys:", Object.keys(settings));
        // 代理设置回填
        const proxy = settings.agent_proxy || {};
        document.getElementById("proxy_enabled").checked = !!proxy.enabled;
        document.getElementById("proxy_url").value = proxy.url || "";
      } catch (e) {
        console.error("加载设置失败:", e);
      }
      loadServerConnection();
      loadVersionInfo();
    })();
  },
  unmount() {
    console.log("[settings] unmount()");
  }
};

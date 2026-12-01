const BUILTIN_PROVIDER = "tigerAgent";

export function slugifyProviderKey(name) {
  const out = String(name || "").replace(/[^0-9a-zA-Z]/g, "").toLowerCase();
  return out || "cloud";
}

export function slugifyModelId(name) {
  let out = "";
  let prevDash = false;
  for (const ch of String(name || "")) {
    if (/[0-9a-zA-Z.]/.test(ch)) {
      out += ch.toLowerCase();
      prevDash = false;
    } else if ((/\s/.test(ch) || ch === "-" || ch === "_") && out && !prevDash) {
      out += "-";
      prevDash = true;
    }
  }
  out = out.replace(/[-.]+$/, "");
  return out || "model";
}

export function cloudProvidersFromSettings(view) {
  const out = [];
  const list = view && Array.isArray(view.providers) ? view.providers : [];
  list.forEach(function (provider) {
    const key = String(provider && provider.key || "");
    if (!key || key === "local" || key === BUILTIN_PROVIDER) return;
    const models = Array.isArray(provider.models) ? provider.models : [];
    const first = models[0] || {};
    out.push({
      key,
      name: provider.name || key,
      base_url: provider.base_url || "",
      api_key: "",
      has_key: provider.has_key === true,
      context_window: Number(first.context_window || first.ctx_size || 0),
      model_id: first.id || slugifyModelId(provider.name || key),
      supports_images: first.supports_images === true,
      can_reason: first.can_reason === true,
    });
  });
  return out;
}

export function providerPayload(input) {
  const name = String(input && input.name || "").trim();
  const key = slugifyProviderKey(name);
  const modelId = String(input && input.model_id || "").trim();
  if (!modelId) throw new Error("模型ID不能为空");
  const canReason = !!(input && input.can_reason);
  const model = {
    id: modelId,
    name,
    ctx_size: Number(input.context_window) || 0,
    context_window: Number(input.context_window) || 0,
    supports_images: !!(input && input.supports_images),
    can_reason: canReason,
    reasoning_levels: canReason ? ["low", "medium", "high"] : null,
    default_reasoning_effort: canReason ? "medium" : null,
  };
  return {
    key,
    provider: {
      name,
      base_url: String(input.base_url || "").trim(),
      type: "openai-compat",
      api_key: String(input.api_key || ""),
      models: [model],
    },
  };
}

export function validateMCPInput(input) {
  const name = String(input && input.name || "").trim();
  if (!name) throw new Error("MCP 名称不能为空");
  if (name.length > 64) throw new Error("MCP 名称过长（最多 64 字符）");
  if (!/^[0-9A-Za-z_.-]+$/.test(name)) {
    throw new Error("MCP 名称只能包含字母、数字、下划线、连字符和点");
  }
  let kind = String(input.type || "").trim().toLowerCase() || "stdio";
  if (kind !== "stdio" && kind !== "http" && kind !== "sse") {
    throw new Error("MCP 类型必须是 stdio / http / sse");
  }
  if (kind === "stdio") {
    if (!String(input.command || "").trim()) throw new Error("stdio 类型必须填写命令");
  } else {
    const url = String(input.url || "").trim();
    if (!url) throw new Error(kind + " 类型必须填写 URL");
    if (!/^https?:\/\//i.test(url)) throw new Error("URL 必须以 http:// 或 https:// 开头");
  }
  if (Number(input.timeout) > 3600) throw new Error("超时不能超过 3600 秒");
  return { name, kind };
}

export function mcpConfigValue(input, kind) {
  const out = { type: kind };
  if (kind === "stdio") {
    out.command = String(input.command || "").trim();
    const args = (Array.isArray(input.args) ? input.args : [])
      .map(function (a) { return String(a || "").trim(); })
      .filter(Boolean);
    if (args.length) out.args = args;
    if (input.env && Object.keys(input.env).length) out.env = input.env;
  } else {
    out.url = String(input.url || "").trim();
    if (input.headers && Object.keys(input.headers).length) out.headers = input.headers;
  }
  if (Number(input.timeout) > 0) out.timeout = Number(input.timeout);
  if (input.disabled) out.disabled = true;
  return out;
}

export function mcpServersFromSettings(view) {
  const out = [];
  const list = view && Array.isArray(view.mcp) ? view.mcp : [];
  list.forEach(function (cfg) {
    if (!cfg || !cfg.name) return;
    out.push({
      name: cfg.name,
      type: cfg.type || "stdio",
      command: cfg.command || "",
      args: Array.isArray(cfg.args) ? cfg.args.slice() : [],
      env: Object.assign({}, cfg.env || {}),
      url: cfg.url || "",
      headers: Object.assign({}, cfg.headers || {}),
      timeout: Number(cfg.timeout || 0),
      disabled: cfg.disabled === true,
    });
  });
  out.sort(function (a, b) { return a.name < b.name ? -1 : a.name > b.name ? 1 : 0; });
  return out;
}

export function workDirDefault(dirs) {
  const list = Array.isArray(dirs) ? dirs : [];
  const picked = list.find(function (d) { return d && d.is_default; }) || list[0];
  const path = picked && picked.path ? String(picked.path).trim() : "";
  return path || ".";
}

export function normalizeWorkDirList(dirs) {
  const list = Array.isArray(dirs) ? dirs : [];
  const seen = new Set();
  const out = [];
  list.forEach(function (d) {
    const p = String(d && d.path || "").trim();
    if (!p) return;
    const key = p;
    if (seen.has(key)) return;
    seen.add(key);
    out.push({ path: p, is_default: !!d.is_default });
  });
  if (out.length && !out.some(function (d) { return d.is_default; })) out[0].is_default = true;
  if (out.filter(function (d) { return d.is_default; }).length > 1) {
    let first = true;
    out.forEach(function (d) {
      if (d.is_default) {
        d.is_default = first;
        first = false;
      }
    });
  }
  return out;
}

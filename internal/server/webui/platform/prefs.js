const PREFS_KEY = "tiger_web_prefs";

const DEFAULT_PREFS = {
  agent_default_provider: "",
  agent_thinking_enabled: true,
  agent_reasoning_effort: "",
  agent_temperature: null,
  agent_concurrent_sessions: true,
};

export function loadPrefs() {
  try {
    const raw = JSON.parse(localStorage.getItem(PREFS_KEY) || "{}");
    return Object.assign({}, DEFAULT_PREFS, raw && typeof raw === "object" ? raw : {});
  } catch (_) {
    return Object.assign({}, DEFAULT_PREFS);
  }
}

export function savePrefs(patch) {
  const next = Object.assign({}, loadPrefs(), patch || {});
  try {
    localStorage.setItem(PREFS_KEY, JSON.stringify(next));
  } catch (_) {}
  return next;
}

export function localSettings() {
  const prefs = loadPrefs();
  let language = "";
  try { language = localStorage.getItem("tiger_lang") || ""; } catch (_) {}
  return Object.assign({}, prefs, { language });
}

export function saveLocalSettings(settings) {
  const s = settings || {};
  if (typeof s.language === "string") {
    try { localStorage.setItem("tiger_lang", s.language); } catch (_) {}
  }
  return savePrefs({
    agent_default_provider: s.agent_default_provider || "",
    agent_thinking_enabled: s.agent_thinking_enabled !== false,
    agent_reasoning_effort: s.agent_reasoning_effort || "",
    agent_temperature: typeof s.agent_temperature === "number" ? s.agent_temperature : null,
    agent_concurrent_sessions: s.agent_concurrent_sessions !== false,
  });
}

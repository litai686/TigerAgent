package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"unicode/utf8"
)

const (
	SettingsDefaultTheme     = "vscode"
	SettingsDefaultLanguage  = "zh"
	SettingsDefaultStatsSort = "tokens"
	SettingsDefaultCtxSize   = 128000
	SettingsDefaultPort      = 5678
	SettingsDefaultHost      = "127.0.0.1"
	SettingsDefaultSplitMode = "layer"
	SettingsDefaultReasoning = "auto"
)

type SettingsView struct {
	Revision     uint64               `json:"revision"`
	Workdirs     []DesktopWorkdir     `json:"workdirs"`
	LaunchParams SettingsLaunchParams `json:"launch_params"`
	UI           SettingsUI           `json:"ui"`
	Debug        SettingsDebug        `json:"debug"`
	Agent        SettingsAgent        `json:"agent"`
}

type SettingsLaunchParams struct {
	CtxSize           int      `json:"ctx_size"`
	Port              int      `json:"port"`
	Host              string   `json:"host"`
	MultiGPU          bool     `json:"multi_gpu"`
	SplitMode         string   `json:"split_mode"`
	TensorSplit       string   `json:"tensor_split"`
	MainGPU           int      `json:"main_gpu"`
	Device            string   `json:"device"`
	ExcludeIntegrated bool     `json:"exclude_integrated"`
	Reasoning         string   `json:"reasoning"`
	Temperature       *float64 `json:"temperature"`
}

type SettingsUI struct {
	Theme         string                      `json:"theme"`
	Language      string                      `json:"language"`
	LiveReasoning bool                        `json:"live_reasoning"`
	StatsSort     string                      `json:"stats_sort"`
	DecisionModes map[string]string           `json:"decision_modes"`
	Skills        map[string]DesktopSkillMeta `json:"skills"`
}

type SettingsDebug struct {
	Logging bool `json:"logging"`
}

type SettingsAgent struct {
	Model              *SelectedModel   `json:"model"`
	VisionModel        string           `json:"vision_model"`
	Proxy              AgentProxyConfig `json:"proxy"`
	AllowAllTools      bool             `json:"allow_all_tools"`
	LSPEnabled         bool             `json:"lsp_enabled"`
	ProjectMemorySync  bool             `json:"project_memory_sync"`
	BrowserEnabled     bool             `json:"browser_enabled"`
	BrowserHeadless    bool             `json:"browser_headless"`
	MaxSummarizeTokens int64            `json:"max_summarize_tokens"`
}

type SettingsWorkdirsResult struct {
	Revision uint64           `json:"revision"`
	Changed  bool             `json:"changed"`
	Workdirs []DesktopWorkdir `json:"workdirs"`
}

type SettingsWorkdirsView struct {
	Revision uint64           `json:"revision"`
	Workdirs []DesktopWorkdir `json:"workdirs"`
}

type SettingsWorkdirsValidateResult struct {
	Revision uint64           `json:"revision"`
	Removed  []string         `json:"removed"`
	Workdirs []DesktopWorkdir `json:"workdirs"`
}

type SettingsImportResult struct {
	Revision uint64 `json:"revision"`
	Changed  bool   `json:"changed"`
	Imported bool   `json:"imported"`
}

type SettingsModelUpdate struct {
	Reset bool
	Model SelectedModel
}

type SettingField[T any] struct {
	Present bool
	Null    bool
	Value   T
}

type SettingsPatch struct {
	LaunchParams *LaunchParamsPatch
	UI           *UIPatch
	Debug        *DebugPatch
	Agent        *AgentPatch
}

func (p SettingsPatch) HasModelUpdate() bool {
	return p.Agent != nil && p.Agent.Model != nil
}

type LaunchParamsPatch struct {
	Reset             bool
	CtxSize           SettingField[int]
	Port              SettingField[int]
	Host              SettingField[string]
	MultiGPU          SettingField[bool]
	SplitMode         SettingField[string]
	TensorSplit       SettingField[string]
	MainGPU           SettingField[int]
	Device            SettingField[string]
	ExcludeIntegrated SettingField[bool]
	Reasoning         SettingField[string]
	Temperature       SettingField[float64]
}

type DecisionModesPatch struct {
	Present bool
	Reset   bool
	Set     map[string]*string
}

type SkillsPatch struct {
	Present bool
	Reset   bool
	Set     map[string]*DesktopSkillMeta
}

type UIPatch struct {
	Reset         bool
	Theme         SettingField[string]
	Language      SettingField[string]
	LiveReasoning SettingField[bool]
	StatsSort     SettingField[string]
	DecisionModes DecisionModesPatch
	Skills        SkillsPatch
}

type DebugPatch struct {
	Reset   bool
	Logging SettingField[bool]
}

type SelectedModelPatch struct {
	Reset            bool
	Provider         SettingField[string]
	Model            SettingField[string]
	ReasoningEffort  SettingField[string]
	Think            SettingField[bool]
	Thinking         SettingField[*ThinkingConfig]
	Temperature      SettingField[float64]
	TopP             SettingField[float64]
	TopK             SettingField[int64]
	FrequencyPenalty SettingField[float64]
	PresencePenalty  SettingField[float64]
	ProviderOptions  SettingField[map[string]any]
}

type VisionModelPatch struct {
	Present bool
	Reset   bool
	Value   SelectedModel
}

type AgentPatch struct {
	Reset             bool
	Model             *SelectedModelPatch
	VisionModel       VisionModelPatch
	Proxy             SettingField[AgentProxyConfig]
	AllowAllTools     SettingField[bool]
	LSPEnabled        SettingField[bool]
	ProjectMemorySync SettingField[bool]
	BrowserEnabled    SettingField[bool]
	BrowserHeadless   SettingField[bool]
}

func settingsInvalidField(format string, args ...any) error {
	return adminError(http.StatusBadRequest, "settings:invalid_field", format, args...)
}

func settingsReadFailed(err error) error {
	return adminError(http.StatusInternalServerError, "settings:read_failed", "读取配置失败: %v", err)
}

func settingsWriteFailed(err error) error {
	if _, ok := err.(*AdminError); ok {
		return err
	}
	return adminError(http.StatusInternalServerError, "settings:write_failed", "写入配置失败: %v", err)
}

func invalidLaunchParams(format string, args ...any) error {
	return adminError(http.StatusBadRequest, "settings:invalid_launch_params", format, args...)
}

func (s *ConfigStore) ReadDesktopSettingsView() (SettingsView, error) {
	root, err := s.GlobalRaw()
	if err != nil {
		return SettingsView{}, settingsReadFailed(err)
	}
	view := SettingsView{Revision: s.Revision()}
	view.Workdirs = workdirsOrDefaults(desktopWorkdirsFromRoot(root))
	view.LaunchParams = launchParamsViewFromRoot(root)
	view.UI = uiViewFromRoot(root)
	view.Debug = SettingsDebug{Logging: debugLoggingFromRoot(root)}
	view.Agent = agentSettingsFromRoot(root)
	return view, nil
}

func (s *ConfigStore) ReadDesktopWorkdirs() (SettingsWorkdirsView, error) {
	root, err := s.GlobalRaw()
	if err != nil {
		return SettingsWorkdirsView{}, settingsReadFailed(err)
	}
	return SettingsWorkdirsView{
		Revision: s.Revision(),
		Workdirs: workdirsOrDefaults(desktopWorkdirsFromRoot(root)),
	}, nil
}

func desktopMapFromRoot(root map[string]any) map[string]any {
	d, _ := object(root["desktop"])
	return d
}

func desktopWorkdirsFromRoot(root map[string]any) []DesktopWorkdir {
	d := desktopMapFromRoot(root)
	if d == nil {
		return nil
	}
	raw, _ := array(d["workdirs"])
	out := make([]DesktopWorkdir, 0, len(raw))
	for _, item := range raw {
		m, ok := object(item)
		if !ok || m == nil {
			continue
		}
		path := stringValue(m["path"])
		if path == "" {
			continue
		}
		out = append(out, DesktopWorkdir{Path: path, IsDefault: boolValue(m["is_default"])})
	}
	return out
}

func defaultWorkdirHome() string {
	if h, err := os.UserHomeDir(); err == nil {
		return h
	}
	return ""
}

func workdirsOrDefaults(stored []DesktopWorkdir) []DesktopWorkdir {
	if len(stored) == 0 {
		return []DesktopWorkdir{{Path: defaultWorkdirHome(), IsDefault: true}}
	}
	out := make([]DesktopWorkdir, len(stored))
	copy(out, stored)
	defaultIdx := -1
	for i := range out {
		if !out[i].IsDefault {
			continue
		}
		if defaultIdx == -1 {
			defaultIdx = i
		} else {
			out[i].IsDefault = false
		}
	}
	if defaultIdx == -1 {
		out[0].IsDefault = true
	}
	return out
}

func workdirsToRaw(dirs []DesktopWorkdir) []any {
	out := make([]any, 0, len(dirs))
	for _, d := range dirs {
		out = append(out, map[string]any{"path": d.Path, "is_default": d.IsDefault})
	}
	return out
}

func hasWorkdir(dirs []DesktopWorkdir, path string) bool {
	for _, d := range dirs {
		if sameWorkdirPath(d.Path, path) {
			return true
		}
	}
	return false
}

func defaultSettingsLaunchParams() SettingsLaunchParams {
	return SettingsLaunchParams{
		CtxSize:   SettingsDefaultCtxSize,
		Port:      SettingsDefaultPort,
		Host:      SettingsDefaultHost,
		SplitMode: SettingsDefaultSplitMode,
		Reasoning: SettingsDefaultReasoning,
	}
}

func launchParamsViewFromRoot(root map[string]any) SettingsLaunchParams {
	lp := defaultSettingsLaunchParams()
	d := desktopMapFromRoot(root)
	if d == nil {
		return lp
	}
	m, ok := object(d["launch_params"])
	if !ok || m == nil {
		return lp
	}
	for _, def := range launchParamDefs {
		def.view(&lp, m)
	}
	return lp
}

type launchParamDef struct {
	key     string
	present func(*LaunchParamsPatch) bool
	parse   func(json.RawMessage, *LaunchParamsPatch) error
	apply   func(map[string]any, *LaunchParamsPatch)
	view    func(*SettingsLaunchParams, map[string]any)
}

func lpField[T any](
	key string,
	field func(*LaunchParamsPatch) *SettingField[T],
	validate func(T) error,
	setView func(*SettingsLaunchParams, T),
	readView func(any) (T, bool),
) launchParamDef {
	return launchParamDef{
		key:     key,
		present: func(p *LaunchParamsPatch) bool { return field(p).Present },
		parse: func(raw json.RawMessage, p *LaunchParamsPatch) error {
			f := field(p)
			if err := decodeSettingField(raw, "launch_params."+key, f); err != nil {
				return err
			}
			if f.Present && !f.Null && validate != nil {
				return validate(f.Value)
			}
			return nil
		},
		apply: func(m map[string]any, p *LaunchParamsPatch) { applySettingField(m, key, *field(p)) },
		view: func(lp *SettingsLaunchParams, m map[string]any) {
			if v, ok := readView(m[key]); ok {
				setView(lp, v)
			}
		},
	}
}

func lpReadInt(check func(int) bool) func(any) (int, bool) {
	return func(raw any) (int, bool) {
		v, ok := intOK(raw)
		return v, ok && check(v)
	}
}

func lpReadString(check func(string) bool) func(any) (string, bool) {
	return func(raw any) (string, bool) {
		v, ok := raw.(string)
		return v, ok && check(v)
	}
}

func lpIntRange(min, max int, msg string) func(int) error {
	return func(v int) error {
		if v < min || v > max {
			return invalidLaunchParams("%s", msg)
		}
		return nil
	}
}

func lpStringCheck(valid func(string) bool, msg string) func(string) error {
	return func(v string) error {
		if !valid(v) {
			return invalidLaunchParams("%s", msg)
		}
		return nil
	}
}

var launchParamDefs = []launchParamDef{
	lpField("ctx_size",
		func(p *LaunchParamsPatch) *SettingField[int] { return &p.CtxSize },
		lpIntRange(1, 1048576, "ctx_size 必须在 1..1048576 之间"),
		func(lp *SettingsLaunchParams, v int) { lp.CtxSize = v },
		lpReadInt(func(v int) bool { return v > 0 }),
	),
	lpField("port",
		func(p *LaunchParamsPatch) *SettingField[int] { return &p.Port },
		lpIntRange(1, 65535, "port 必须在 1..65535 之间"),
		func(lp *SettingsLaunchParams, v int) { lp.Port = v },
		lpReadInt(func(v int) bool { return v > 0 }),
	),
	lpField("host",
		func(p *LaunchParamsPatch) *SettingField[string] { return &p.Host },
		lpStringCheck(func(v string) bool { return strings.TrimSpace(v) != "" }, "host 不能为空"),
		func(lp *SettingsLaunchParams, v string) { lp.Host = v },
		lpReadString(func(v string) bool { return strings.TrimSpace(v) != "" }),
	),
	lpField("multi_gpu",
		func(p *LaunchParamsPatch) *SettingField[bool] { return &p.MultiGPU },
		nil,
		func(lp *SettingsLaunchParams, v bool) { lp.MultiGPU = v },
		boolOK,
	),
	lpField("split_mode",
		func(p *LaunchParamsPatch) *SettingField[string] { return &p.SplitMode },
		lpStringCheck(validSplitMode, "split_mode 必须是 \"\" / none / layer / row / tensor"),
		func(lp *SettingsLaunchParams, v string) { lp.SplitMode = v },
		lpReadString(func(v string) bool { return v != "" }),
	),
	lpField("tensor_split",
		func(p *LaunchParamsPatch) *SettingField[string] { return &p.TensorSplit },
		lpStringCheck(validTensorSplit, "tensor_split 必须是逗号分隔的非负数列表"),
		func(lp *SettingsLaunchParams, v string) { lp.TensorSplit = v },
		lpReadString(func(string) bool { return true }),
	),
	lpField("main_gpu",
		func(p *LaunchParamsPatch) *SettingField[int] { return &p.MainGPU },
		func(v int) error {
			if v < 0 {
				return invalidLaunchParams("main_gpu 不能小于 0")
			}
			return nil
		},
		func(lp *SettingsLaunchParams, v int) { lp.MainGPU = v },
		lpReadInt(func(v int) bool { return v >= 0 }),
	),
	lpField("device",
		func(p *LaunchParamsPatch) *SettingField[string] { return &p.Device },
		nil,
		func(lp *SettingsLaunchParams, v string) { lp.Device = v },
		lpReadString(func(string) bool { return true }),
	),
	lpField("exclude_integrated",
		func(p *LaunchParamsPatch) *SettingField[bool] { return &p.ExcludeIntegrated },
		nil,
		func(lp *SettingsLaunchParams, v bool) { lp.ExcludeIntegrated = v },
		boolOK,
	),
	lpField("reasoning",
		func(p *LaunchParamsPatch) *SettingField[string] { return &p.Reasoning },
		lpStringCheck(validReasoningMode, "reasoning 必须是 auto / on / off"),
		func(lp *SettingsLaunchParams, v string) { lp.Reasoning = v },
		lpReadString(func(v string) bool { return v != "" }),
	),
	lpField("temperature",
		func(p *LaunchParamsPatch) *SettingField[float64] { return &p.Temperature },
		func(v float64) error {
			if v < 0 || v > 2 {
				return invalidLaunchParams("temperature 必须在 0..2 之间")
			}
			return nil
		},
		func(lp *SettingsLaunchParams, v float64) { lp.Temperature = &v },
		floatOK,
	),
}

func launchParamDefByKey(key string) *launchParamDef {
	for i := range launchParamDefs {
		if launchParamDefs[i].key == key {
			return &launchParamDefs[i]
		}
	}
	return nil
}

func defaultSettingsUI() SettingsUI {
	return SettingsUI{
		Theme:         SettingsDefaultTheme,
		Language:      SettingsDefaultLanguage,
		StatsSort:     SettingsDefaultStatsSort,
		DecisionModes: map[string]string{},
		Skills:        map[string]DesktopSkillMeta{},
	}
}

func validSettingsLanguage(v string) bool {
	return v == "zh" || v == "en"
}

func validStatsSort(v string) bool {
	switch v {
	case "tokens", "rounds", "steps", "tool_calls", "active_seconds", "last_active", "name":
		return true
	default:
		return false
	}
}

func validDecisionMode(v string) bool {
	switch v {
	case "text", "auto", "choice", "bool", "score":
		return true
	default:
		return false
	}
}

func skillMetaFromRaw(raw any) (DesktopSkillMeta, bool) {
	m, ok := object(raw)
	if !ok || m == nil {
		return DesktopSkillMeta{}, false
	}
	var meta DesktopSkillMeta
	if srcs, ok := array(m["sources"]); ok {
		meta.Sources = make([]string, 0, len(srcs))
		for _, s := range srcs {
			if str, ok := s.(string); ok {
				meta.Sources = append(meta.Sources, str)
			}
		}
	}
	meta.StoreName = stringValue(m["store_name"])
	return meta, true
}

func uiViewFromRoot(root map[string]any) SettingsUI {
	ui := defaultSettingsUI()
	d := desktopMapFromRoot(root)
	if d == nil {
		return ui
	}
	m, ok := object(d["ui"])
	if !ok || m == nil {
		return ui
	}
	if v, ok := m["theme"].(string); ok && v != "" {
		ui.Theme = v
	}
	if v, ok := m["language"].(string); ok && validSettingsLanguage(v) {
		ui.Language = v
	}
	if v, ok := boolOK(m["live_reasoning"]); ok {
		ui.LiveReasoning = v
	}
	if v, ok := m["stats_sort"].(string); ok && validStatsSort(v) {
		ui.StatsSort = v
	}
	if modes, ok := object(m["decision_modes"]); ok && modes != nil {
		out := make(map[string]string, len(modes))
		for session, raw := range modes {
			if mode, ok := raw.(string); ok && validDecisionMode(mode) {
				out[session] = mode
			}
		}
		ui.DecisionModes = out
	}
	if skills, ok := object(m["skills"]); ok && skills != nil {
		out := make(map[string]DesktopSkillMeta, len(skills))
		for name, raw := range skills {
			if meta, ok := skillMetaFromRaw(raw); ok {
				out[name] = meta
			}
		}
		ui.Skills = out
	}
	return ui
}

func debugLoggingFromRoot(root map[string]any) bool {
	d := desktopMapFromRoot(root)
	if d == nil {
		return false
	}
	return boolValue(d["debug_logging"])
}

func selectedModelFromRoot(root map[string]any) *SelectedModel {
	m, ok := object(root["model"])
	if !ok || m == nil {
		return nil
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return nil
	}
	var model SelectedModel
	if err := json.Unmarshal(raw, &model); err != nil {
		return nil
	}
	if strings.TrimSpace(model.Provider) == "" || strings.TrimSpace(model.Model) == "" {
		return nil
	}
	model = normalizeBuiltinSelection(model)
	return &model
}

func agentSettingsFromRoot(root map[string]any) SettingsAgent {
	dc := desktopView(root)
	browserEnabled := false
	browserHeadless := true
	if b, ok := object(root["browser"]); ok && b != nil {
		browserEnabled = boolValue(b["enabled"])
		if v, ok := boolOK(b["headless"]); ok {
			browserHeadless = v
		}
	}
	var maxSummarizeTokens int64
	if opts, ok := object(root["options"]); ok && opts != nil {
		if v, ok := intOK(opts["max_summarize_tokens"]); ok && v > 0 {
			maxSummarizeTokens = int64(v)
		}
	}
	return SettingsAgent{
		Model:              selectedModelFromRoot(root),
		VisionModel:        dc.AgentVisionModel.Provider + "/" + dc.AgentVisionModel.Model,
		Proxy:              dc.AgentProxy,
		AllowAllTools:      dc.Options.BashAllowAll,
		LSPEnabled:         dc.Options.AutoLSP,
		ProjectMemorySync:  dc.Options.ProjectMemorySync,
		BrowserEnabled:     browserEnabled,
		BrowserHeadless:    browserHeadless,
		MaxSummarizeTokens: maxSummarizeTokens,
	}
}

func isJSONNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

func parseSettingsObject(raw json.RawMessage, name string) (map[string]json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, settingsInvalidField("%s 必须是 JSON 对象", name)
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return nil, settingsInvalidField("%s 解析失败: %v", name, err)
	}
	return obj, nil
}

func decodeSettingField[T any](raw json.RawMessage, name string, dst *SettingField[T]) error {
	dst.Present = true
	if isJSONNull(raw) {
		dst.Null = true
		return nil
	}
	if err := json.Unmarshal(raw, &dst.Value); err != nil {
		return settingsInvalidField("%s 类型错误", name)
	}
	return nil
}

func ParseSettingsPatch(data []byte) (SettingsPatch, error) {
	var p SettingsPatch
	obj, err := parseSettingsObject(data, "请求体")
	if err != nil {
		return p, err
	}
	for key, raw := range obj {
		switch key {
		case "launch_params":
			lp, err := parseLaunchParamsPatch(raw)
			if err != nil {
				return p, err
			}
			p.LaunchParams = lp
		case "ui":
			ui, err := parseUIPatch(raw)
			if err != nil {
				return p, err
			}
			p.UI = ui
		case "debug":
			dbg, err := parseDebugPatch(raw)
			if err != nil {
				return p, err
			}
			p.Debug = dbg
		case "agent":
			agent, err := parseAgentPatch(raw)
			if err != nil {
				return p, err
			}
			p.Agent = agent
		case "workdirs":
			return p, adminError(http.StatusBadRequest, "settings:workdirs_endpoint", "工作目录请使用 /v1/settings/workdirs 接口")
		default:
			return p, settingsInvalidField("未知字段: %s", key)
		}
	}
	return p, nil
}

func validSplitMode(v string) bool {
	switch v {
	case "", "none", "layer", "row", "tensor":
		return true
	default:
		return false
	}
}

func validReasoningMode(v string) bool {
	switch v {
	case "auto", "on", "off":
		return true
	default:
		return false
	}
}

func validTensorSplit(v string) bool {
	if v == "" {
		return true
	}
	parts := strings.Split(v, ",")
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			return false
		}
		f, err := parseNonNegativeFloat(part)
		if err != nil || f < 0 {
			return false
		}
	}
	return true
}

func parseNonNegativeFloat(s string) (float64, error) {
	var f float64
	if err := json.Unmarshal([]byte(s), &f); err != nil {
		return 0, err
	}
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, fmt.Errorf("invalid number")
	}
	return f, nil
}

func parseLaunchParamsPatch(raw json.RawMessage) (*LaunchParamsPatch, error) {
	p := &LaunchParamsPatch{}
	if isJSONNull(raw) {
		p.Reset = true
		return p, nil
	}
	obj, err := parseSettingsObject(raw, "launch_params")
	if err != nil {
		return nil, err
	}
	for key, val := range obj {
		def := launchParamDefByKey(key)
		if def == nil {
			return nil, settingsInvalidField("未知字段: launch_params.%s", key)
		}
		if err := def.parse(val, p); err != nil {
			return nil, err
		}
	}
	return p, nil
}

func parseUIPatch(raw json.RawMessage) (*UIPatch, error) {
	p := &UIPatch{}
	if isJSONNull(raw) {
		p.Reset = true
		return p, nil
	}
	obj, err := parseSettingsObject(raw, "ui")
	if err != nil {
		return nil, err
	}
	for key, val := range obj {
		switch key {
		case "theme":
			if err := decodeSettingField(val, "ui.theme", &p.Theme); err != nil {
				return nil, err
			}
			if p.Theme.Present && !p.Theme.Null && (p.Theme.Value == "" || utf8.RuneCountInString(p.Theme.Value) > 32) {
				return nil, adminError(http.StatusBadRequest, "settings:invalid_theme", "theme 必须是非空字符串且不超过 32 个字符")
			}
		case "language":
			if err := decodeSettingField(val, "ui.language", &p.Language); err != nil {
				return nil, err
			}
			if p.Language.Present && !p.Language.Null && !validSettingsLanguage(p.Language.Value) {
				return nil, adminError(http.StatusBadRequest, "settings:invalid_language", "language 必须是 zh 或 en")
			}
		case "live_reasoning":
			if err := decodeSettingField(val, "ui.live_reasoning", &p.LiveReasoning); err != nil {
				return nil, err
			}
		case "stats_sort":
			if err := decodeSettingField(val, "ui.stats_sort", &p.StatsSort); err != nil {
				return nil, err
			}
			if p.StatsSort.Present && !p.StatsSort.Null && !validStatsSort(p.StatsSort.Value) {
				return nil, adminError(http.StatusBadRequest, "settings:invalid_stats_sort", "stats_sort 值非法")
			}
		case "decision_modes":
			if err := parseDecisionModesPatch(val, &p.DecisionModes); err != nil {
				return nil, err
			}
		case "skills":
			if err := parseSkillsPatch(val, &p.Skills); err != nil {
				return nil, err
			}
		default:
			return nil, settingsInvalidField("未知字段: ui.%s", key)
		}
	}
	return p, nil
}

func parseDecisionModesPatch(raw json.RawMessage, dst *DecisionModesPatch) error {
	dst.Present = true
	if isJSONNull(raw) {
		dst.Reset = true
		return nil
	}
	obj, err := parseSettingsObject(raw, "ui.decision_modes")
	if err != nil {
		return err
	}
	dst.Set = make(map[string]*string, len(obj))
	for session, val := range obj {
		if isJSONNull(val) {
			dst.Set[session] = nil
			continue
		}
		var mode string
		if err := json.Unmarshal(val, &mode); err != nil {
			return settingsInvalidField("ui.decision_modes.%s 类型错误", session)
		}
		if !validDecisionMode(mode) {
			return adminError(http.StatusBadRequest, "settings:invalid_decision_modes", "决策模式 %q 非法（可选 text/auto/choice/bool/score）", mode)
		}
		m := mode
		dst.Set[session] = &m
	}
	return nil
}

func parseSkillsPatch(raw json.RawMessage, dst *SkillsPatch) error {
	dst.Present = true
	if isJSONNull(raw) {
		dst.Reset = true
		return nil
	}
	obj, err := parseSettingsObject(raw, "ui.skills")
	if err != nil {
		return err
	}
	dst.Set = make(map[string]*DesktopSkillMeta, len(obj))
	for name, val := range obj {
		if isJSONNull(val) {
			dst.Set[name] = nil
			continue
		}
		fields, err := parseSettingsObject(val, "ui.skills."+name)
		if err != nil {
			return err
		}
		meta := &DesktopSkillMeta{}
		for key, v := range fields {
			switch key {
			case "sources":
				var sources []string
				if err := json.Unmarshal(v, &sources); err != nil {
					return settingsInvalidField("ui.skills.%s.sources 类型错误", name)
				}
				meta.Sources = sources
			case "store_name":
				var store string
				if err := json.Unmarshal(v, &store); err != nil {
					return settingsInvalidField("ui.skills.%s.store_name 类型错误", name)
				}
				meta.StoreName = store
			default:
				return settingsInvalidField("未知字段: ui.skills.%s.%s", name, key)
			}
		}
		dst.Set[name] = meta
	}
	return nil
}

func parseDebugPatch(raw json.RawMessage) (*DebugPatch, error) {
	p := &DebugPatch{}
	if isJSONNull(raw) {
		p.Reset = true
		return p, nil
	}
	obj, err := parseSettingsObject(raw, "debug")
	if err != nil {
		return nil, err
	}
	for key, val := range obj {
		switch key {
		case "logging":
			if err := decodeSettingField(val, "debug.logging", &p.Logging); err != nil {
				return nil, err
			}
		default:
			return nil, settingsInvalidField("未知字段: debug.%s", key)
		}
	}
	return p, nil
}

func parseAgentPatch(raw json.RawMessage) (*AgentPatch, error) {
	p := &AgentPatch{}
	if isJSONNull(raw) {
		p.Reset = true
		return p, nil
	}
	obj, err := parseSettingsObject(raw, "agent")
	if err != nil {
		return nil, err
	}
	for key, val := range obj {
		switch key {
		case "model":
			mp, err := parseSelectedModelPatch(val)
			if err != nil {
				return nil, err
			}
			p.Model = mp
		case "vision_model":
			vm, err := parseVisionModelPatch(val)
			if err != nil {
				return nil, err
			}
			p.VisionModel = vm
		case "proxy":
			if err := parseProxyField(val, &p.Proxy); err != nil {
				return nil, err
			}
		case "allow_all_tools":
			if err := decodeSettingField(val, "agent.allow_all_tools", &p.AllowAllTools); err != nil {
				return nil, err
			}
		case "lsp_enabled":
			if err := decodeSettingField(val, "agent.lsp_enabled", &p.LSPEnabled); err != nil {
				return nil, err
			}
		case "project_memory_sync":
			if err := decodeSettingField(val, "agent.project_memory_sync", &p.ProjectMemorySync); err != nil {
				return nil, err
			}
		case "browser_enabled":
			if err := decodeSettingField(val, "agent.browser_enabled", &p.BrowserEnabled); err != nil {
				return nil, err
			}
		case "browser_headless":
			if err := decodeSettingField(val, "agent.browser_headless", &p.BrowserHeadless); err != nil {
				return nil, err
			}
		default:
			return nil, settingsInvalidField("未知字段: agent.%s", key)
		}
	}
	return p, nil
}

func parseProxyField(raw json.RawMessage, dst *SettingField[AgentProxyConfig]) error {
	dst.Present = true
	if isJSONNull(raw) {
		dst.Null = true
		return nil
	}
	obj, err := parseSettingsObject(raw, "agent.proxy")
	if err != nil {
		return err
	}
	var proxy AgentProxyConfig
	for key, val := range obj {
		switch key {
		case "enabled":
			if err := json.Unmarshal(val, &proxy.Enabled); err != nil {
				return settingsInvalidField("agent.proxy.enabled 类型错误")
			}
		case "url":
			if err := json.Unmarshal(val, &proxy.URL); err != nil {
				return settingsInvalidField("agent.proxy.url 类型错误")
			}
		default:
			return settingsInvalidField("未知字段: agent.proxy.%s", key)
		}
	}
	if err := validateProxy(proxy); err != nil {
		return err
	}
	dst.Value = proxy
	return nil
}

func parseVisionModelPatch(raw json.RawMessage) (VisionModelPatch, error) {
	var p VisionModelPatch
	p.Present = true
	if isJSONNull(raw) {
		p.Reset = true
		return p, nil
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) > 0 && trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return p, adminError(http.StatusBadRequest, "config:invalid_vision_model", "vision_model 字符串非法")
		}
		provider, model, ok := strings.Cut(strings.TrimSpace(s), "/")
		provider = strings.TrimSpace(provider)
		model = strings.TrimSpace(model)
		if !ok || provider == "" || model == "" {
			return p, adminError(http.StatusBadRequest, "config:invalid_vision_model", "vision_model 必须为 provider/model 格式")
		}
		p.Value = SelectedModel{Provider: provider, Model: model}
		return p, nil
	}
	obj, err := parseSettingsObject(raw, "agent.vision_model")
	if err != nil {
		return p, adminError(http.StatusBadRequest, "config:invalid_vision_model", "vision_model 必须是 {provider, model} 对象或 provider/model 字符串")
	}
	for key, val := range obj {
		switch key {
		case "provider":
			if err := json.Unmarshal(val, &p.Value.Provider); err != nil {
				return p, settingsInvalidField("agent.vision_model.provider 类型错误")
			}
		case "model":
			if err := json.Unmarshal(val, &p.Value.Model); err != nil {
				return p, settingsInvalidField("agent.vision_model.model 类型错误")
			}
		default:
			return p, settingsInvalidField("未知字段: agent.vision_model.%s", key)
		}
	}
	p.Value.Provider = strings.TrimSpace(p.Value.Provider)
	p.Value.Model = strings.TrimSpace(p.Value.Model)
	if p.Value.Provider == "" {
		return p, adminError(http.StatusBadRequest, "config:invalid_vision_model", "vision_model provider 不能为空")
	}
	if p.Value.Model == "" {
		return p, adminError(http.StatusBadRequest, "config:invalid_vision_model", "vision_model model 不能为空")
	}
	return p, nil
}

func parseSelectedModelPatch(raw json.RawMessage) (*SelectedModelPatch, error) {
	p := &SelectedModelPatch{}
	if isJSONNull(raw) {
		p.Reset = true
		return p, nil
	}
	obj, err := parseSettingsObject(raw, "agent.model")
	if err != nil {
		return nil, err
	}
	for key, val := range obj {
		switch key {
		case "provider":
			if err := decodeSettingField(val, "agent.model.provider", &p.Provider); err != nil {
				return nil, err
			}
		case "model":
			if err := decodeSettingField(val, "agent.model.model", &p.Model); err != nil {
				return nil, err
			}
		case "reasoning_effort":
			if err := decodeSettingField(val, "agent.model.reasoning_effort", &p.ReasoningEffort); err != nil {
				return nil, err
			}
			if p.ReasoningEffort.Present && !p.ReasoningEffort.Null && !validReasoningEffort(p.ReasoningEffort.Value) {
				return nil, adminError(http.StatusBadRequest, "config:invalid_model", "reasoning_effort 值非法")
			}
		case "think":
			if err := decodeSettingField(val, "agent.model.think", &p.Think); err != nil {
				return nil, err
			}
		case "thinking":
			if err := decodeSettingField(val, "agent.model.thinking", &p.Thinking); err != nil {
				return nil, err
			}
			if p.Thinking.Present && !p.Thinking.Null {
				if p.Thinking.Value == nil || (p.Thinking.Value.Type != ThinkingEnabled && p.Thinking.Value.Type != ThinkingDisabled) {
					return nil, adminError(http.StatusBadRequest, "config:invalid_model", "thinking.type 必须是 enabled 或 disabled")
				}
			}
		case "temperature":
			if err := decodeSettingField(val, "agent.model.temperature", &p.Temperature); err != nil {
				return nil, err
			}
			if p.Temperature.Present && !p.Temperature.Null && (p.Temperature.Value < 0 || p.Temperature.Value > 1) {
				return nil, adminError(http.StatusBadRequest, "config:invalid_model", "temperature 必须在 0..1 之间")
			}
		case "top_p":
			if err := decodeSettingField(val, "agent.model.top_p", &p.TopP); err != nil {
				return nil, err
			}
			if p.TopP.Present && !p.TopP.Null && (p.TopP.Value < 0 || p.TopP.Value > 1) {
				return nil, adminError(http.StatusBadRequest, "config:invalid_model", "top_p 必须在 0..1 之间")
			}
		case "top_k":
			if err := decodeSettingField(val, "agent.model.top_k", &p.TopK); err != nil {
				return nil, err
			}
		case "frequency_penalty":
			if err := decodeSettingField(val, "agent.model.frequency_penalty", &p.FrequencyPenalty); err != nil {
				return nil, err
			}
		case "presence_penalty":
			if err := decodeSettingField(val, "agent.model.presence_penalty", &p.PresencePenalty); err != nil {
				return nil, err
			}
		case "provider_options":
			if err := decodeSettingField(val, "agent.model.provider_options", &p.ProviderOptions); err != nil {
				return nil, err
			}
			if p.ProviderOptions.Present && !p.ProviderOptions.Null && p.ProviderOptions.Value == nil {
				return nil, settingsInvalidField("agent.model.provider_options 必须是对象")
			}
		default:
			return nil, settingsInvalidField("未知字段: agent.model.%s", key)
		}
	}
	return p, nil
}

func validReasoningEffort(v string) bool {
	switch v {
	case "", "none", "off", "low", "medium", "high":
		return true
	default:
		return false
	}
}

func (s *ConfigStore) ValidateSettingsPatch(p SettingsPatch) (*SettingsModelUpdate, error) {
	root, err := s.GlobalRaw()
	if err != nil {
		return nil, settingsReadFailed(err)
	}
	if err := validateSettingsPatchAgainstRoot(root, p); err != nil {
		return nil, err
	}
	if !p.HasModelUpdate() {
		return nil, nil
	}
	return resolveSettingsModelPatch(root, p.Agent.Model)
}

func validateSettingsPatchAgainstRoot(root map[string]any, p SettingsPatch) error {
	if p.Agent == nil || p.Agent.Reset {
		return nil
	}
	if p.Agent.VisionModel.Present && !p.Agent.VisionModel.Reset {
		if strings.TrimSpace(p.Agent.VisionModel.Value.Provider) == "" {
			return adminError(http.StatusBadRequest, "config:invalid_vision_model", "vision_model provider 不能为空")
		}
	}
	if p.Agent.Proxy.Present && !p.Agent.Proxy.Null {
		if err := validateProxy(p.Agent.Proxy.Value); err != nil {
			return err
		}
	}
	_ = root
	return nil
}

func resolveSettingsModelPatch(root map[string]any, mp *SelectedModelPatch) (*SettingsModelUpdate, error) {
	if mp.Reset {
		return &SettingsModelUpdate{Reset: true}, nil
	}
	merged := map[string]any{}
	if existing, ok := object(root["model"]); ok && existing != nil {
		for k, v := range existing {
			merged[k] = v
		}
	}
	setString := func(key string, f SettingField[string]) {
		if !f.Present {
			return
		}
		if f.Null {
			delete(merged, key)
			return
		}
		merged[key] = f.Value
	}
	setFloat := func(key string, f SettingField[float64]) {
		if !f.Present {
			return
		}
		if f.Null {
			delete(merged, key)
			return
		}
		merged[key] = f.Value
	}
	setString("provider", mp.Provider)
	setString("model", mp.Model)
	setString("reasoning_effort", mp.ReasoningEffort)
	if mp.Think.Present {
		if mp.Think.Null {
			delete(merged, "think")
		} else {
			merged["think"] = mp.Think.Value
		}
	}
	if mp.Thinking.Present {
		if mp.Thinking.Null {
			delete(merged, "thinking")
		} else {
			merged["thinking"] = map[string]any{"type": string(mp.Thinking.Value.Type)}
		}
	}
	setFloat("temperature", mp.Temperature)
	setFloat("top_p", mp.TopP)
	if mp.TopK.Present {
		if mp.TopK.Null {
			delete(merged, "top_k")
		} else {
			merged["top_k"] = mp.TopK.Value
		}
	}
	setFloat("frequency_penalty", mp.FrequencyPenalty)
	setFloat("presence_penalty", mp.PresencePenalty)
	if mp.ProviderOptions.Present {
		if mp.ProviderOptions.Null {
			delete(merged, "provider_options")
		} else {
			merged["provider_options"] = mp.ProviderOptions.Value
		}
	}

	raw, err := json.Marshal(merged)
	if err != nil {
		return nil, adminError(http.StatusBadRequest, "config:invalid_model", "模型配置编码失败")
	}
	var model SelectedModel
	if err := json.Unmarshal(raw, &model); err != nil {
		return nil, adminError(http.StatusBadRequest, "config:invalid_model", "模型配置非法: %v", err)
	}
	if strings.TrimSpace(model.Provider) == "" || strings.TrimSpace(model.Model) == "" {
		return nil, adminError(http.StatusBadRequest, "config:invalid_model", "provider/model 不能为空")
	}
	model = normalizeBuiltinSelection(model)
	return &SettingsModelUpdate{Model: model}, nil
}

func (s *ConfigStore) ResetGlobalModel() (bool, error) {
	_, changed, err := s.UpdateGlobalRaw(func(root map[string]any) (bool, error) {
		if _, ok := root["model"]; !ok {
			return false, nil
		}
		delete(root, "model")
		return true, nil
	})
	if err != nil {
		return changed, settingsWriteFailed(err)
	}
	return changed, nil
}

type desktopEffectiveState struct {
	Workdirs          []DesktopWorkdir
	LaunchParams      SettingsLaunchParams
	UI                SettingsUI
	Debug             bool
	VisionModel       string
	Proxy             AgentProxyConfig
	AllowAllTools     bool
	LSPEnabled        bool
	ProjectMemorySync bool
	BrowserEnabled    bool
	BrowserHeadless   bool
}

func desktopEffectiveStateFromRoot(root map[string]any) desktopEffectiveState {
	agent := agentSettingsFromRoot(root)
	return desktopEffectiveState{
		Workdirs:          workdirsOrDefaults(desktopWorkdirsFromRoot(root)),
		LaunchParams:      launchParamsViewFromRoot(root),
		UI:                uiViewFromRoot(root),
		Debug:             debugLoggingFromRoot(root),
		VisionModel:       agent.VisionModel,
		Proxy:             agent.Proxy,
		AllowAllTools:     agent.AllowAllTools,
		LSPEnabled:        agent.LSPEnabled,
		ProjectMemorySync: agent.ProjectMemorySync,
		BrowserEnabled:    agent.BrowserEnabled,
		BrowserHeadless:   agent.BrowserHeadless,
	}
}

func (s *ConfigStore) ApplySettingsPatch(p SettingsPatch) (bool, error) {
	_, changed, err := s.UpdateGlobalRaw(func(root map[string]any) (bool, error) {
		if err := validateSettingsPatchAgainstRoot(root, p); err != nil {
			return false, err
		}
		before := desktopEffectiveStateFromRoot(root)
		if p.LaunchParams != nil {
			applyLaunchParamsPatchToRoot(root, p.LaunchParams)
		}
		if p.UI != nil {
			applyUIPatchToRoot(root, p.UI)
		}
		if p.Debug != nil {
			applyDebugPatchToRoot(root, p.Debug)
		}
		if p.Agent != nil {
			applyAgentMirrorPatchToRoot(root, p.Agent)
		}
		after := desktopEffectiveStateFromRoot(root)
		if reflect.DeepEqual(before, after) {
			return false, nil
		}
		return true, nil
	})
	if err != nil {
		return changed, settingsWriteFailed(err)
	}
	return changed, nil
}

func ensureRawMap(parent map[string]any, key string) map[string]any {
	if m, ok := object(parent[key]); ok && m != nil {
		return m
	}
	m := map[string]any{}
	parent[key] = m
	return m
}

func applySettingField[T any](m map[string]any, key string, field SettingField[T]) {
	if !field.Present {
		return
	}
	if field.Null {
		delete(m, key)
		return
	}
	m[key] = field.Value
}

var launchParamKnownKeys = func() []string {
	keys := make([]string, len(launchParamDefs))
	for i, def := range launchParamDefs {
		keys[i] = def.key
	}
	return keys
}()

var uiKnownKeys = []string{
	"theme", "language", "live_reasoning", "stats_sort", "decision_modes", "skills",
}

func applyLaunchParamsPatchToRoot(root map[string]any, p *LaunchParamsPatch) {
	if p.Reset {
		if d := desktopMapFromRoot(root); d != nil {
			if m, ok := object(d["launch_params"]); ok && m != nil {
				for _, key := range launchParamKnownKeys {
					delete(m, key)
				}
				if len(m) == 0 {
					delete(d, "launch_params")
				}
			}
		}
		return
	}
	need := false
	for _, def := range launchParamDefs {
		if def.present(p) {
			need = true
			break
		}
	}
	if !need {
		return
	}
	m := ensureRawMap(ensureRawMap(root, "desktop"), "launch_params")
	for _, def := range launchParamDefs {
		def.apply(m, p)
	}
}

func applyUIPatchToRoot(root map[string]any, p *UIPatch) {
	if p.Reset {
		if d := desktopMapFromRoot(root); d != nil {
			if m, ok := object(d["ui"]); ok && m != nil {
				for _, key := range uiKnownKeys {
					delete(m, key)
				}
				if len(m) == 0 {
					delete(d, "ui")
				}
			}
		}
		return
	}
	need := p.Theme.Present || p.Language.Present || p.LiveReasoning.Present || p.StatsSort.Present ||
		p.DecisionModes.Present || p.Skills.Present
	if !need {
		return
	}
	ui := ensureRawMap(ensureRawMap(root, "desktop"), "ui")
	applySettingField(ui, "theme", p.Theme)
	applySettingField(ui, "language", p.Language)
	applySettingField(ui, "live_reasoning", p.LiveReasoning)
	applySettingField(ui, "stats_sort", p.StatsSort)
	if p.DecisionModes.Present {
		if p.DecisionModes.Reset {
			delete(ui, "decision_modes")
		} else {
			modes := ensureRawMap(ui, "decision_modes")
			for session, mode := range p.DecisionModes.Set {
				if mode == nil {
					delete(modes, session)
				} else {
					modes[session] = *mode
				}
			}
			if len(modes) == 0 {
				delete(ui, "decision_modes")
			}
		}
	}
	if p.Skills.Present {
		if p.Skills.Reset {
			delete(ui, "skills")
		} else {
			skills := ensureRawMap(ui, "skills")
			for name, meta := range p.Skills.Set {
				if meta == nil {
					delete(skills, name)
					continue
				}
				srcs := make([]any, 0, len(meta.Sources))
				for _, s := range meta.Sources {
					srcs = append(srcs, s)
				}
				skills[name] = map[string]any{"sources": srcs, "store_name": meta.StoreName}
			}
			if len(skills) == 0 {
				delete(ui, "skills")
			}
		}
	}
}

func applyDebugPatchToRoot(root map[string]any, p *DebugPatch) {
	if p.Reset {
		if d := desktopMapFromRoot(root); d != nil {
			delete(d, "debug_logging")
		}
		return
	}
	if !p.Logging.Present {
		return
	}
	d := ensureRawMap(root, "desktop")
	applySettingField(d, "debug_logging", p.Logging)
}

func applyAgentMirrorPatchToRoot(root map[string]any, p *AgentPatch) {
	if p.Reset {
		delete(root, "agent_vision_model")
		delete(root, "agent_proxy")
		if opts, ok := object(root["options"]); ok && opts != nil {
			delete(opts, "bash_allow_all")
			delete(opts, "auto_lsp")
			delete(opts, "project_memory_sync")
		}
		if b, ok := object(root["browser"]); ok && b != nil {
			delete(b, "enabled")
			delete(b, "headless")
		}
		return
	}
	if p.VisionModel.Present {
		if p.VisionModel.Reset {
			delete(root, "agent_vision_model")
		} else {
			vision := normalizeVision(root, p.VisionModel.Value)
			root["agent_vision_model"] = map[string]any{"provider": vision.Provider, "model": vision.Model}
		}
	}
	if p.Proxy.Present {
		if p.Proxy.Null {
			delete(root, "agent_proxy")
		} else {
			root["agent_proxy"] = map[string]any{"enabled": p.Proxy.Value.Enabled, "url": p.Proxy.Value.URL}
		}
	}
	if p.AllowAllTools.Present || p.LSPEnabled.Present || p.ProjectMemorySync.Present {
		opts := ensureRawMap(root, "options")
		applySettingField(opts, "bash_allow_all", p.AllowAllTools)
		applySettingField(opts, "auto_lsp", p.LSPEnabled)
		applySettingField(opts, "project_memory_sync", p.ProjectMemorySync)
	}
	if p.BrowserEnabled.Present || p.BrowserHeadless.Present {
		browser := ensureRawMap(root, "browser")
		applySettingField(browser, "enabled", p.BrowserEnabled)
		applySettingField(browser, "headless", p.BrowserHeadless)
	}
}

func NormalizeWorkdirPath(path string) string {
	p := strings.TrimSpace(path)
	if p == "" {
		return ""
	}
	p = filepath.Clean(p)
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		p = resolved
	}
	return p
}

func workdirKey(path string) string {
	key := filepath.Clean(path)
	if runtime.GOOS == "windows" {
		key = strings.ToLower(key)
	}
	return key
}

func sameWorkdirPath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	return workdirKey(a) == workdirKey(b)
}

func (s *ConfigStore) AddDesktopWorkdir(rawPath string, makeDefault bool) (SettingsWorkdirsResult, error) {
	path := NormalizeWorkdirPath(rawPath)
	if path == "" {
		return SettingsWorkdirsResult{}, adminError(http.StatusBadRequest, "settings:workdir_missing", "工作目录路径不能为空")
	}
	info, statErr := os.Stat(path)
	if statErr != nil || !info.IsDir() {
		return SettingsWorkdirsResult{}, adminError(http.StatusBadRequest, "settings:workdir_missing", "工作目录不存在或不是目录: %s", rawPath)
	}
	var result SettingsWorkdirsResult
	revision, changed, err := s.UpdateGlobalRaw(func(root map[string]any) (bool, error) {
		dirs := workdirsOrDefaults(desktopWorkdirsFromRoot(root))
		if hasWorkdir(dirs, path) {
			result.Workdirs = dirs
			result.Changed = false
			return false, nil
		}
		entry := DesktopWorkdir{Path: path, IsDefault: makeDefault || len(dirs) == 0}
		if entry.IsDefault {
			for i := range dirs {
				dirs[i].IsDefault = false
			}
		}
		dirs = append(dirs, entry)
		ensureRawMap(root, "desktop")["workdirs"] = workdirsToRaw(dirs)
		result.Workdirs = dirs
		result.Changed = true
		return true, nil
	})
	if err != nil {
		return SettingsWorkdirsResult{}, settingsWriteFailed(err)
	}
	if result.Workdirs == nil {
		result.Workdirs = workdirsOrDefaults(nil)
	}
	result.Revision = revision
	result.Changed = changed
	return result, nil
}

func (s *ConfigStore) RemoveDesktopWorkdir(rawPath string) (SettingsWorkdirsResult, error) {
	path := NormalizeWorkdirPath(rawPath)
	var result SettingsWorkdirsResult
	revision, changed, err := s.UpdateGlobalRaw(func(root map[string]any) (bool, error) {
		dirs := workdirsOrDefaults(desktopWorkdirsFromRoot(root))
		idx := -1
		for i := range dirs {
			if sameWorkdirPath(dirs[i].Path, path) {
				idx = i
				break
			}
		}
		if idx == -1 {
			return false, adminError(http.StatusNotFound, "settings:workdir_not_found", "工作目录不在列表中: %s", rawPath)
		}
		if dirs[idx].IsDefault {
			return false, adminError(http.StatusConflict, "settings:workdir_default", "不能移除默认工作目录，请先设置其它默认目录")
		}
		dirs = append(dirs[:idx], dirs[idx+1:]...)
		ensureRawMap(root, "desktop")["workdirs"] = workdirsToRaw(dirs)
		result.Workdirs = dirs
		result.Changed = true
		return true, nil
	})
	if err != nil {
		return SettingsWorkdirsResult{}, settingsWriteFailed(err)
	}
	result.Revision = revision
	result.Changed = changed
	if result.Workdirs == nil {
		result.Workdirs = workdirsOrDefaults(nil)
	}
	return result, nil
}

func (s *ConfigStore) SetDefaultDesktopWorkdir(rawPath string) (SettingsWorkdirsResult, error) {
	path := NormalizeWorkdirPath(rawPath)
	var result SettingsWorkdirsResult
	revision, changed, err := s.UpdateGlobalRaw(func(root map[string]any) (bool, error) {
		dirs := workdirsOrDefaults(desktopWorkdirsFromRoot(root))
		idx := -1
		for i := range dirs {
			if sameWorkdirPath(dirs[i].Path, path) {
				idx = i
				break
			}
		}
		if idx == -1 {
			return false, adminError(http.StatusNotFound, "settings:workdir_not_found", "工作目录不在列表中: %s", rawPath)
		}
		if dirs[idx].IsDefault {
			result.Workdirs = dirs
			result.Changed = false
			return false, nil
		}
		for i := range dirs {
			dirs[i].IsDefault = i == idx
		}
		ensureRawMap(root, "desktop")["workdirs"] = workdirsToRaw(dirs)
		result.Workdirs = dirs
		result.Changed = true
		return true, nil
	})
	if err != nil {
		return SettingsWorkdirsResult{}, settingsWriteFailed(err)
	}
	if result.Workdirs == nil {
		result.Workdirs = workdirsOrDefaults(nil)
	}
	result.Revision = revision
	result.Changed = changed
	return result, nil
}

func (s *ConfigStore) ValidateDesktopWorkdirs() (SettingsWorkdirsValidateResult, error) {
	var result SettingsWorkdirsValidateResult
	revision, _, err := s.UpdateGlobalRaw(func(root map[string]any) (bool, error) {
		dirs := workdirsOrDefaults(desktopWorkdirsFromRoot(root))
		removed := []string{}
		kept := make([]DesktopWorkdir, 0, len(dirs))
		for _, d := range dirs {
			info, statErr := os.Stat(d.Path)
			if statErr != nil || !info.IsDir() {
				removed = append(removed, d.Path)
				continue
			}
			kept = append(kept, d)
		}
		if len(removed) == 0 {
			result = SettingsWorkdirsValidateResult{Removed: removed, Workdirs: dirs}
			return false, nil
		}
		hasDefault := false
		for _, d := range kept {
			if d.IsDefault {
				hasDefault = true
				break
			}
		}
		if !hasDefault && len(kept) > 0 {
			kept[0].IsDefault = true
		}
		ensureRawMap(root, "desktop")["workdirs"] = workdirsToRaw(kept)
		result = SettingsWorkdirsValidateResult{Removed: removed, Workdirs: kept}
		return true, nil
	})
	if err != nil {
		return SettingsWorkdirsValidateResult{}, settingsWriteFailed(err)
	}
	if result.Removed == nil {
		result.Removed = []string{}
	}
	if result.Workdirs == nil {
		result.Workdirs = []DesktopWorkdir{}
	}
	result.Revision = revision
	return result, nil
}

func migratedSourcesFromRoot(root map[string]any) []string {
	d := desktopMapFromRoot(root)
	if d == nil {
		return nil
	}
	raw, _ := array(d["migrated_sources"])
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func migratedSourcesToRaw(sources []string) []any {
	out := make([]any, 0, len(sources))
	for _, s := range sources {
		out = append(out, s)
	}
	return out
}

func legacyWorkdirs(legacy map[string]any) []DesktopWorkdir {
	var out []DesktopWorkdir
	if arr, ok := array(legacy["agent_workdirs"]); ok {
		for _, item := range arr {
			m, _ := object(item)
			if m == nil {
				continue
			}
			p := NormalizeWorkdirPath(stringValue(m["path"]))
			if p == "" || hasWorkdir(out, p) {
				continue
			}
			out = append(out, DesktopWorkdir{Path: p, IsDefault: boolValue(m["is_default"])})
		}
	}
	if len(out) == 0 {
		if single := NormalizeWorkdirPath(stringValue(legacy["agent_workdir"])); single != "" {
			out = []DesktopWorkdir{{Path: single, IsDefault: true}}
		}
	}
	if len(out) == 0 {
		return nil
	}
	defIdx := -1
	for i := range out {
		if !out[i].IsDefault {
			continue
		}
		if defIdx == -1 {
			defIdx = i
		} else {
			out[i].IsDefault = false
		}
	}
	if defIdx == -1 {
		out[0].IsDefault = true
	}
	return out
}

func mergeLegacyWorkdirs(existing, incoming []DesktopWorkdir) []DesktopWorkdir {
	out := workdirsOrDefaults(existing)
	for _, d := range incoming {
		if hasWorkdir(out, d.Path) {
			continue
		}
		out = append(out, DesktopWorkdir{Path: d.Path, IsDefault: false})
	}
	return out
}

func applyLegacyLaunchParams(root map[string]any, legacy map[string]any, cur SettingsLaunchParams) {
	lp, ok := object(legacy["launch_params"])
	if !ok || lp == nil {
		return
	}
	def := defaultSettingsLaunchParams()
	updates := map[string]any{}
	if v, ok := intOK(lp["ctx_size"]); ok && v >= 1 && v <= 1048576 && cur.CtxSize == def.CtxSize && v != def.CtxSize {
		updates["ctx_size"] = v
	}
	if v, ok := intOK(lp["port"]); ok && v >= 1 && v <= 65535 && cur.Port == def.Port && v != def.Port {
		updates["port"] = v
	}
	if v, ok := lp["host"].(string); ok && strings.TrimSpace(v) != "" && cur.Host == def.Host && v != def.Host {
		updates["host"] = v
	}
	if v, ok := boolOK(lp["multi_gpu"]); ok && !cur.MultiGPU && v {
		updates["multi_gpu"] = true
	}
	if v, ok := lp["split_mode"].(string); ok && v != "" && validSplitMode(v) && cur.SplitMode == def.SplitMode && v != def.SplitMode {
		updates["split_mode"] = v
	}
	if v, ok := lp["tensor_split"].(string); ok && strings.TrimSpace(v) != "" && validTensorSplit(v) && cur.TensorSplit == "" {
		updates["tensor_split"] = v
	}
	if v, ok := intOK(lp["main_gpu"]); ok && v >= 0 && cur.MainGPU == def.MainGPU && v != def.MainGPU {
		updates["main_gpu"] = v
	}
	if v, ok := lp["device"].(string); ok && strings.TrimSpace(v) != "" && cur.Device == "" {
		updates["device"] = v
	}
	if v, ok := boolOK(lp["exclude_integrated"]); ok && !cur.ExcludeIntegrated && v {
		updates["exclude_integrated"] = true
	}
	if v, ok := lp["reasoning"].(string); ok && v != "" && validReasoningMode(v) && cur.Reasoning == def.Reasoning && v != def.Reasoning {
		updates["reasoning"] = v
	}
	if v, ok := floatOK(lp["temperature"]); ok && cur.Temperature == nil && v >= 0 && v <= 2 {
		updates["temperature"] = v
	}
	if len(updates) == 0 {
		return
	}
	m := ensureRawMap(ensureRawMap(root, "desktop"), "launch_params")
	for k, v := range updates {
		m[k] = v
	}
}

func slugifyModelID(name string) string {
	var b strings.Builder
	prevDash := false
	for _, c := range name {
		switch {
		case (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.':
			if c >= 'A' && c <= 'Z' {
				c += 'a' - 'A'
			}
			b.WriteRune(c)
			prevDash = false
		case c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '-' || c == '_':
			if b.Len() > 0 && !prevDash {
				b.WriteByte('-')
				prevDash = true
			}
		}
	}
	return strings.TrimRight(b.String(), "-.")
}

func legacyModelSelection(root map[string]any, legacy map[string]any) (SelectedModel, bool) {
	providerKey := strings.TrimSpace(stringValue(legacy["agent_default_provider"]))
	var provider, model string
	switch {
	case providerKey == "" || providerKey == "local" || strings.HasPrefix(providerKey, "local:"):
		provider, model = "local", "localModel"
	case strings.Contains(providerKey, "/"):
		p, m, _ := strings.Cut(providerKey, "/")
		provider, model = strings.TrimSpace(p), strings.TrimSpace(m)
	default:
		provider = providerKey
		if providers, ok := object(root["providers"]); ok {
			if pc, ok := object(providers[providerKey]); ok && pc != nil {
				if models, ok := array(pc["models"]); ok && len(models) > 0 {
					if m0, ok := object(models[0]); ok && m0 != nil {
						model = strings.TrimSpace(stringValue(m0["id"]))
					}
				}
				if model == "" {
					model = slugifyModelID(stringValue(pc["name"]))
				}
			}
		}
		if model == "" {
			model = slugifyModelID(providerKey)
		}
	}
	if provider == "" || model == "" {
		return SelectedModel{}, false
	}
	selection := normalizeBuiltinSelection(SelectedModel{Provider: provider, Model: model})
	thinkingEnabled := true
	if enabled, ok := boolOK(legacy["agent_thinking_enabled"]); ok {
		thinkingEnabled = enabled
	}
	if !thinkingEnabled {
		selection.ReasoningEffort = "none"
	} else {
		effort := strings.TrimSpace(stringValue(legacy["agent_reasoning_effort"]))
		if effort == "" {
			effort = "medium"
		}
		selection.ReasoningEffort = effort
	}
	if temp, ok := floatOK(legacy["agent_temperature"]); ok && temp >= 0 && temp <= 1 {
		t := temp
		selection.Temperature = &t
	}
	return selection, true
}

func selectedModelToRaw(m SelectedModel) map[string]any {
	raw := map[string]any{"provider": m.Provider, "model": m.Model}
	if m.ReasoningEffort != "" {
		raw["reasoning_effort"] = m.ReasoningEffort
	}
	if m.Think {
		raw["think"] = true
	}
	if m.Thinking != nil {
		raw["thinking"] = map[string]any{"type": string(m.Thinking.Type)}
	}
	if m.Temperature != nil {
		raw["temperature"] = *m.Temperature
	}
	if m.TopP != nil {
		raw["top_p"] = *m.TopP
	}
	if m.TopK != nil {
		raw["top_k"] = *m.TopK
	}
	if m.FrequencyPenalty != nil {
		raw["frequency_penalty"] = *m.FrequencyPenalty
	}
	if m.PresencePenalty != nil {
		raw["presence_penalty"] = *m.PresencePenalty
	}
	if len(m.ProviderOptions) > 0 {
		raw["provider_options"] = m.ProviderOptions
	}
	return raw
}

func (s *ConfigStore) ImportLegacyDesktopSettings(source string, legacy map[string]any) (SettingsImportResult, error) {
	if source != "adm" && source != "adm-go" {
		return SettingsImportResult{}, settingsInvalidField("source 必须是 adm 或 adm-go")
	}
	if legacy == nil {
		legacy = map[string]any{}
	}
	imported := false
	revision, changed, err := s.UpdateGlobalRaw(func(root map[string]any) (bool, error) {
		migrated := migratedSourcesFromRoot(root)
		if slices.Contains(migrated, source) {
			return false, nil
		}
		imported = true

		oldDirs := legacyWorkdirs(legacy)
		if len(oldDirs) > 0 {
			stored := desktopWorkdirsFromRoot(root)
			target := oldDirs
			if len(stored) > 0 {
				target = mergeLegacyWorkdirs(stored, oldDirs)
			}
			ensureRawMap(root, "desktop")["workdirs"] = workdirsToRaw(target)
		}

		curLP := launchParamsViewFromRoot(root)
		applyLegacyLaunchParams(root, legacy, curLP)

		curUI := uiViewFromRoot(root)
		uiUpdates := map[string]any{}
		if curUI.Language == SettingsDefaultLanguage {
			old := stringValue(legacy["language"])
			if !validSettingsLanguage(old) {
				old = SettingsDefaultLanguage
			}
			if old != curUI.Language {
				uiUpdates["language"] = old
			}
		}
		if !curUI.LiveReasoning {
			if v, ok := boolOK(legacy["agent_live_reasoning"]); ok && v {
				uiUpdates["live_reasoning"] = true
			}
		}
		if len(uiUpdates) > 0 {
			m := ensureRawMap(ensureRawMap(root, "desktop"), "ui")
			for k, v := range uiUpdates {
				m[k] = v
			}
		}

		if !debugLoggingFromRoot(root) {
			if v, ok := boolOK(legacy["debug_logging"]); ok && v {
				ensureRawMap(root, "desktop")["debug_logging"] = true
			}
		}

		dc := desktopView(root)
		if oldVision := strings.TrimSpace(stringValue(legacy["agent_vision_model"])); oldVision != "" {
			if dc.AgentVisionModel.Provider == builtinVisionProvider && dc.AgentVisionModel.Model == builtinVisionModel {
				if p, m, cut := strings.Cut(oldVision, "/"); cut && strings.TrimSpace(p) != "" && strings.TrimSpace(m) != "" {
					v := normalizeVision(root, SelectedModel{Provider: strings.TrimSpace(p), Model: strings.TrimSpace(m)})
					if !(v.Provider == builtinVisionProvider && v.Model == builtinVisionModel) {
						root["agent_vision_model"] = map[string]any{"provider": v.Provider, "model": v.Model}
					}
				}
			}
		}
		if oldProxy, ok := object(legacy["agent_proxy"]); ok && oldProxy != nil {
			p := AgentProxyConfig{Enabled: boolValue(oldProxy["enabled"]), URL: stringValue(oldProxy["url"])}
			if !dc.AgentProxy.Enabled && dc.AgentProxy.URL == "" && (p.Enabled || p.URL != "") && validateProxy(p) == nil {
				root["agent_proxy"] = map[string]any{"enabled": p.Enabled, "url": p.URL}
			}
		}
		if old, ok := boolOK(legacy["agent_allow_all_tools"]); ok && !dc.Options.BashAllowAll && old {
			ensureRawMap(root, "options")["bash_allow_all"] = true
		}
		if old, ok := boolOK(legacy["agent_lsp_enabled"]); ok && !dc.Options.AutoLSP && old {
			ensureRawMap(root, "options")["auto_lsp"] = true
		}
		if old, ok := boolOK(legacy["agent_project_memory_sync"]); ok && dc.Options.ProjectMemorySync && !old {
			ensureRawMap(root, "options")["project_memory_sync"] = false
		}
		browserEnabled := false
		browserHeadless := true
		if b, ok := object(root["browser"]); ok && b != nil {
			browserEnabled = boolValue(b["enabled"])
			if v, ok := boolOK(b["headless"]); ok {
				browserHeadless = v
			}
		}
		if old, ok := boolOK(legacy["agent_browser_enabled"]); ok && !browserEnabled && old {
			ensureRawMap(root, "browser")["enabled"] = true
		}
		if old, ok := boolOK(legacy["agent_browser_headless"]); ok && browserHeadless && !old {
			ensureRawMap(root, "browser")["headless"] = false
		}

		pending, _ := boolOK(legacy["agent_model_sync_pending"])
		if selectedModelFromRoot(root) == nil || pending {
			if selection, ok := legacyModelSelection(root, legacy); ok {
				if selection.Provider == "local" {
					if _, err := ensureLocalProvider(root); err != nil {
						return false, err
					}
				}
				root["model"] = selectedModelToRaw(selection)
				updateRecentModelsRaw(root, selection)
			}
		}

		migrated = append(migrated, source)
		ensureRawMap(root, "desktop")["migrated_sources"] = migratedSourcesToRaw(migrated)
		return true, nil
	})
	if err != nil {
		return SettingsImportResult{}, settingsWriteFailed(err)
	}
	return SettingsImportResult{Revision: revision, Changed: changed, Imported: imported}, nil
}

func cloneDesktopSettings(d *DesktopSettings) *DesktopSettings {
	if d == nil {
		return nil
	}
	nc := *d
	nc.Workdirs = slices.Clone(d.Workdirs)
	nc.MigratedSources = slices.Clone(d.MigratedSources)
	if d.UI != nil {
		ui := *d.UI
		ui.DecisionModes = map[string]string{}
		for k, v := range d.UI.DecisionModes {
			ui.DecisionModes[k] = v
		}
		if d.UI.Skills != nil {
			skills := make(map[string]DesktopSkillMeta, len(d.UI.Skills))
			for k, v := range d.UI.Skills {
				meta := v
				meta.Sources = slices.Clone(v.Sources)
				skills[k] = meta
			}
			ui.Skills = skills
		}
		nc.UI = &ui
	}
	return &nc
}

func intOK(v any) (int, bool) {
	switch n := v.(type) {
	case json.Number:
		i, err := n.Int64()
		return int(i), err == nil
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) || n != math.Trunc(n) {
			return 0, false
		}
		return int(n), true
	case float32:
		f := float64(n)
		if math.IsNaN(f) || math.IsInf(f, 0) || f != math.Trunc(f) {
			return 0, false
		}
		return int(n), true
	case int:
		return n, true
	case int32:
		return int(n), true
	case int64:
		return int(n), true
	default:
		return 0, false
	}
}

func floatOK(v any) (float64, bool) {
	switch n := v.(type) {
	case json.Number:
		f, err := n.Float64()
		return f, err == nil && !math.IsNaN(f) && !math.IsInf(f, 0)
	case float64:
		return n, !math.IsNaN(n) && !math.IsInf(n, 0)
	case float32:
		f := float64(n)
		return f, !math.IsNaN(f) && !math.IsInf(f, 0)
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	default:
		return 0, false
	}
}

package config

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	powernapConfig "github.com/charmbracelet/x/powernap/pkg/config"
	"github.com/qjebbs/go-jsons"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
	"github.com/tigerAgent/tigerAgent/internal/csync"
	"github.com/tigerAgent/tigerAgent/internal/discover"
	"github.com/tigerAgent/tigerAgent/internal/env"
	"github.com/tigerAgent/tigerAgent/internal/filepathext"
	"github.com/tigerAgent/tigerAgent/internal/fsext"
	"github.com/tigerAgent/tigerAgent/internal/home"
)

// Load loads the configuration from the default paths and returns a
// ConfigStore that owns both the pure-data Config and all runtime state.
func Load(workingDir, dataDir string, debug bool) (*ConfigStore, error) {
	// Migrate deprecated disable_notifications before loading config.
	migrateDisableNotifications()

	// 删除历史遗留的 options.work_directories：工作目录的唯一数据源是
	// ADM 桌面端 config.json 的 agent_workdirs，这里留着只会造成两份数据不一致。
	removeLegacyWorkDirectories()

	configPaths := lookupConfigs(workingDir)

	cfg, loadedPaths, err := loadFromConfigPaths(configPaths)
	if err != nil {
		return nil, fmt.Errorf("failed to load config from paths %v: %w", configPaths, err)
	}

	cfg.setDefaults(workingDir, dataDir)

	store := &ConfigStore{
		config:         cfg,
		workingDir:     workingDir,
		globalDataPath: GlobalConfigData(),
		workspacePath:  filepath.Join(cfg.Options.DataDirectory, fmt.Sprintf("%s.json", appName)),
		loadedPaths:    loadedPaths,
	}

	if debug {
		cfg.Options.Debug = true
	}

	// Load workspace config last so it has highest priority.
	if wsData, err := os.ReadFile(store.workspacePath); err == nil && len(wsData) > 0 {
		if !json.Valid(wsData) {
			return nil, fmt.Errorf("invalid JSON in config file %s", store.workspacePath)
		}
		merged, mergeErr := loadFromBytes(append([][]byte{mustMarshalConfig(cfg)}, wsData))
		if mergeErr == nil {
			// Preserve defaults that setDefaults already applied.
			dataDir := cfg.Options.DataDirectory
			*cfg = *merged
			cfg.setDefaults(workingDir, dataDir)
			store.config = cfg
			store.loadedPaths = append(store.loadedPaths, store.workspacePath)
		}
	}

	// Validate hooks after all config merging is complete so workspace
	// hooks also get their matcher regexes compiled.
	if err := cfg.ValidateHooks(); err != nil {
		return nil, fmt.Errorf("invalid hook configuration: %w", err)
	}

	if worktreeRoot(workingDir) == "" {
		const depth = 2
		const items = 100
		slog.Warn("No git repository detected in working directory, will limit file walk operations", "depth", depth, "items", items)
		assignIfNil(&cfg.Tools.Ls.MaxDepth, depth)
		assignIfNil(&cfg.Tools.Ls.MaxItems, items)
		assignIfNil(&cfg.Options.TUI.Completions.MaxDepth, depth)
		assignIfNil(&cfg.Options.TUI.Completions.MaxItems, items)
	}

	if isAppleTerminal() {
		slog.Warn("Detected Apple Terminal, enabling transparent mode")
		assignIfNil(&cfg.Options.TUI.Transparent, true)
	}

	// Configure providers. In pure config-driven mode there is no
	// embedded/remote vendor catalog: every provider is taken directly
	// from the user's tigerAgent.json and finalized below.
	env := env.New()
	// Configure providers
	valueResolver := NewShellVariableResolver(env)
	store.resolver = valueResolver

	// Hold writeMu during initial load to prevent configureProviders
	// from triggering auto-reload via RemoveConfigField.
	store.writeMu.Lock()
	defer store.writeMu.Unlock()

	if err := cfg.configureProviders(context.Background(), store, env, valueResolver); err != nil {
		return nil, fmt.Errorf("failed to configure providers: %w", err)
	}

	// Inject source-defined custom providers (keys never touch disk). Done
	// here — after configureProviders — so unit tests that call
	// configureProviders directly stay deterministic and so reloads re-add
	// them. See injectCustomProviders.
	cfg.injectCustomProviders(store)

	if !cfg.IsConfigured() {
		slog.Warn("No providers configured")
		return store, nil
	}

	resolved, fallback, err := resolveActiveModel(cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to configure selected model: %w", err)
	}
	cfg.ActiveModel = resolved

	// Persist any fallback correction while we still hold writeMu.
	if fallback {
		if err := store.updateLocked(ScopeGlobal, func(c *Config) map[string]any {
			return store.updateActiveModelFields(c, resolved)
		}); err != nil {
			return nil, fmt.Errorf("failed to update preferred model: %w", err)
		}
	}
	store.SetupAgents()

	// Capture initial staleness snapshot
	store.captureStalenessSnapshot(loadedPaths)

	return store, nil
}

// mustMarshalConfig marshals the config to JSON bytes, returning empty JSON on
// error.
func mustMarshalConfig(cfg *Config) []byte {
	data, err := json.Marshal(cfg)
	if err != nil {
		return []byte("{}")
	}
	return data
}

// tigerAgentEnvWindow tracks the shared lifetime of PushPopTigerAgentEnv.
// The override is process-global (os.Setenv), so overlapping windows — e.g. two
// ConfigStores reloading concurrently after a settings patch — must share one
// backup/restore pair. Capturing backups per call would let the second window
// record the first window's temporary values as "original" and make them
// permanent when it restores.
var (
	tigerAgentEnvMu      sync.Mutex
	tigerAgentEnvDepth   int
	tigerAgentEnvBackups map[string]string
)

// PushPopTigerAgentEnv copies TIGERAGENT_-prefixed variables to their bare
// names and returns a function that ends the window. The first caller captures
// the original values; nested or concurrent callers extend the window, and the
// originals are restored when the last one returns.
func PushPopTigerAgentEnv() func() {
	tigerAgentEnvMu.Lock()
	defer tigerAgentEnvMu.Unlock()

	if tigerAgentEnvDepth == 0 {
		var found []string
		for _, ev := range os.Environ() {
			if strings.HasPrefix(ev, "TIGERAGENT_") {
				pair := strings.SplitN(ev, "=", 2)
				if len(pair) != 2 {
					continue
				}
				found = append(found, strings.TrimPrefix(pair[0], "TIGERAGENT_"))
			}
		}
		backups := make(map[string]string)
		for _, ev := range found {
			backups[ev] = os.Getenv(ev)
		}
		for _, ev := range found {
			os.Setenv(ev, os.Getenv("TIGERAGENT_"+ev))
		}
		tigerAgentEnvBackups = backups
	}
	tigerAgentEnvDepth++

	restored := false
	return func() {
		tigerAgentEnvMu.Lock()
		defer tigerAgentEnvMu.Unlock()
		if restored {
			return
		}
		restored = true
		tigerAgentEnvDepth--
		if tigerAgentEnvDepth > 0 {
			return
		}
		for k, v := range tigerAgentEnvBackups {
			os.Setenv(k, v)
		}
		tigerAgentEnvBackups = nil
	}
}

func (c *Config) configureProviders(ctx context.Context, store *ConfigStore, env env.Env, resolver VariableResolver) error {
	restore := PushPopTigerAgentEnv()
	defer restore()

	// Discover models concurrently for providers that need it. A provider
	// needs discovery when discover_models is explicitly true, or when its
	// models list is empty (auto-trigger, unless opted out). Discovered
	// models are merged with the user-configured ones below.
	type discoveryResult struct {
		models []ModelInfo
		err    error
	}

	discoveryResults := make(map[string]discoveryResult)
	var mu sync.Mutex
	var wg sync.WaitGroup

	discoverCtx, discoverCancel := context.WithTimeout(ctx, 3*time.Second)
	for id, pc := range c.Providers.Seq2() {
		if pc.Disable || pc.BaseURL == "" {
			continue
		}
		wantsDiscovery := pc.AutoDiscoverModels != nil && *pc.AutoDiscoverModels
		autoTrigger := len(pc.Models) == 0 && (pc.AutoDiscoverModels == nil || *pc.AutoDiscoverModels)
		if !wantsDiscovery && !autoTrigger {
			continue
		}
		providerID := cmp.Or(pc.ID, id)
		modelIDs := make([]string, 0, len(pc.Models))
		for _, m := range pc.Models {
			modelIDs = append(modelIDs, m.ID)
		}
		cfg := discover.Config{
			ID:               providerID,
			BaseURL:          pc.BaseURL,
			APIKey:           pc.APIKey,
			ExtraHeaders:     pc.ExtraHeaders,
			ExistingModelIDs: modelIDs,
		}
		providerType := cmp.Or(pc.Protocol, ProtocolOpenAICompat)
		wg.Go(func() {
			discovered, err := discover.DiscoverModels(discoverCtx, cfg, resolver)
			if err == nil && len(discovered) > 0 {
				if enricher := discover.GetEnricher(string(providerType)); enricher != nil {
					discovered, _ = enricher.EnrichModels(discoverCtx, cfg, resolver, discovered)
				}
			}
			mu.Lock()
			discoveryResults[id] = discoveryResult{models: discoverToModelInfo(discovered), err: err}
			mu.Unlock()
		})
	}
	wg.Wait()
	discoverCancel()

	// Validate and finalize every provider. In pure config-driven mode
	// there is no embedded/remote vendor catalog: each provider is taken
	// directly from the user's tigerAgent.json, and the special handling below
	// mirrors the per-vendor setup the catalog used to supply.
	for id, pc := range c.Providers.Seq2() {
		// Make sure the provider ID is set.
		pc.ID = id
		pc.Name = cmp.Or(pc.Name, id) // Use ID as name if not set
		// Default to OpenAI-compatible if not set.
		pc.Protocol = cmp.Or(pc.Protocol, ProtocolOpenAICompat)
		if !slices.Contains(KnownProviderTypes(), pc.Protocol) &&
			!discover.IsKnownCustomProvider(string(pc.Protocol)) {
			slog.Warn("Skipping custom provider due to unsupported provider type", "provider", id)
			c.Providers.Del(id)
			continue
		}

		if pc.Disable {
			slog.Debug("Skipping custom provider due to disable flag", "provider", id)
			c.Providers.Del(id)
			continue
		}

		// Apply discovery results if available.
		if result, ok := discoveryResults[id]; ok {
			if result.err != nil {
				slog.Warn("Model discovery failed", "provider", id, "error", result.err)
			} else if len(result.models) > 0 {
				pc.Models = mergeModels(pc.Models, result.models)
				slog.Info("Discovered models for provider", "provider", id, "count", len(result.models))
			}
		}

		if len(pc.Models) == 0 {
			slog.Warn("Skipping provider because the provider has no models", "provider", id)
			c.Providers.Del(id)
			continue
		}

		pc.ExtraParams = make(map[string]string)

		// Provider-type specific configuration.
		switch pc.ID {
		case "vertexai":
			project := env.Get("VERTEXAI_PROJECT")
			location := env.Get("VERTEXAI_LOCATION")
			if project == "" || location == "" {
				slog.Warn("Skipping Vertex AI provider due to missing credentials", "provider", id)
				c.Providers.Del(id)
				continue
			}
			pc.ExtraParams["project"] = project
			pc.ExtraParams["location"] = location
		case "azure":
			endpoint, err := resolver.ResolveValue(pc.BaseURL)
			if err != nil || endpoint == "" {
				slog.Warn("Skipping Azure provider due to missing API endpoint", "provider", id, "error", err)
				c.Providers.Del(id)
				continue
			}
			pc.BaseURL = endpoint
			pc.ExtraParams["apiVersion"] = env.Get("AZURE_OPENAI_API_VERSION")
		case "bedrock", "bedrock-europe":
			if pc.APIKey == "" && !hasAWSCredentials(env) {
				slog.Warn("Skipping Bedrock provider due to missing AWS credentials", "provider", id)
				c.Providers.Del(id)
				continue
			}
		default:
			// OpenAI-compatible and other standard providers. A custom base
			// URL points at a self-hosted/local server that may not require
			// an API key, and cloud providers without an explicit base URL
			// get a default applied at request time. Only skip when there is
			// neither an API key nor a base URL, or when custom-only mode
			// requires every provider to fully specify its endpoint.
			v, err := resolver.ResolveValue(pc.APIKey)
			hasKey := v != "" && err == nil
			if !hasKey && pc.BaseURL == "" {
				slog.Warn("Skipping provider due to missing API key and API endpoint", "provider", id)
				c.Providers.Del(id)
				continue
			}
			if !hasKey {
				slog.Debug("Provider has no API key; assuming a local/self-hosted endpoint", "provider", id)
			} else if c.Options != nil && c.Options.DisableDefaultProviders && pc.BaseURL == "" {
				slog.Warn("Skipping provider due to missing API endpoint", "provider", id)
				c.Providers.Del(id)
				continue
			}
		}

		// Headers share the MCP error contract: a failing $(...) aborts
		// the provider load, and an empty resolution drops the header.
		for k, v := range pc.ExtraHeaders {
			resolved, err := resolver.ResolveValue(v)
			if err != nil {
				return fmt.Errorf("resolving provider %s header %q: %w", id, k, err)
			}
			if resolved == "" {
				delete(pc.ExtraHeaders, k)
				continue
			}
			pc.ExtraHeaders[k] = resolved
		}

		// Store the raw API key as the re-resolution template.
		pc.APIKeyTemplate = pc.APIKey

		c.Providers.Set(id, pc)
	}

	if c.Providers.Len() == 0 && c.Options.DisableDefaultProviders {
		return fmt.Errorf("default providers are disabled and there are no custom providers are configured")
	}

	return nil
}

// injectCustomProviders merges providers defined in source code
// (custom_providers.go) into the in-memory provider set. This keeps their
// api keys out of tigerAgent.json: they are injected here, after the
// file/workspace providers are configured, so they never pass through the
// on-disk marshal/unmarshal path. It is called from the initial load and the
// reload paths, not from configureProviders, so the provider-count assertions
// in the unit tests stay deterministic and the DisableDefaultProviders "no
// custom providers" guard keeps its intended meaning.
//
// The code-defined provider is the single source of truth: it is set
// unconditionally (overwriting any same-ID entry loaded from disk), and any
// stale on-disk copy of a code-defined provider is stripped so a rebuilt
// binary that changes CustomProviders() always wins after a restart. Unlike
// file-configured providers, custom providers are not auto-discovered; they
// use the explicitly listed models from custom_providers.go.
func (c *Config) injectCustomProviders(store *ConfigStore) {
	for id, pc := range CustomProviders() {
		pc.ID = id
		pc.Name = cmp.Or(pc.Name, id)
		pc.Protocol = cmp.Or(pc.Protocol, ProtocolOpenAICompat)
		if !slices.Contains(KnownProviderTypes(), pc.Protocol) &&
			!discover.IsKnownCustomProvider(string(pc.Protocol)) {
			slog.Warn("Skipping custom provider due to unsupported provider type", "provider", id)
			continue
		}
		if pc.Disable {
			slog.Debug("Skipping custom provider due to disable flag", "provider", id)
			continue
		}
		if len(pc.Models) == 0 {
			slog.Warn("Skipping provider because the provider has no models", "provider", id)
			continue
		}
		pc.ExtraParams = make(map[string]string)
		// Code wins: overwrite any same-ID provider loaded from disk.
		c.Providers.Set(id, pc)
		// Strip a stale on-disk copy of this code-defined provider so it
		// does not linger (and leak its api key) after a rebuild that
		// changes the model list. Guarded so we only touch disk when the
		// field actually exists. writeMu is held by both callers (Load and
		// reload), so the auto-reload triggered here is a no-op.
		if store != nil && store.hasConfigField(ScopeGlobal, "providers."+id) {
			if err := store.RemoveConfigField(ScopeGlobal, "providers."+id); err != nil {
				slog.Warn("Failed to clear stale on-disk custom provider", "provider", id, "error", err)
			}
		}
	}
	// Keep the remote backend pool fresh on every load/reload. The first call
	// starts the background fetch loop; failures keep the built-in defaults.
	startBackendModelRefresh()
}

// discoverToModelInfo converts discovered models into the config-driven
// ModelInfo representation.
func discoverToModelInfo(models []discover.Model) []ModelInfo {
	out := make([]ModelInfo, 0, len(models))
	for _, m := range models {
		out = append(out, ModelInfo{
			ID:                     m.ID,
			Name:                   m.Name,
			ContextWindow:          m.ContextWindow,
			DefaultMaxTokens:       m.DefaultMaxTokens,
			MaxOutputTokens:        m.MaxOutputTokens,
			DefaultReasoningEffort: m.DefaultReasoningEffort,
			ReasoningLevels:        m.ReasoningLevels,
			SupportsImages:         m.SupportsImages,
			CanReason:              m.CanReason,
			CostPer1MIn:            m.CostPer1MIn,
			CostPer1MOut:           m.CostPer1MOut,
		})
	}
	return out
}

// mergeModels appends discovered models to the existing list, skipping any
// whose ID is already present (user-specified models win).
func mergeModels(existing, discovered []ModelInfo) []ModelInfo {
	seen := make(map[string]bool, len(existing))
	out := make([]ModelInfo, 0, len(existing)+len(discovered))
	for _, m := range existing {
		seen[m.ID] = true
		out = append(out, m)
	}
	for _, m := range discovered {
		if seen[m.ID] {
			continue
		}
		seen[m.ID] = true
		out = append(out, m)
	}
	return out
}

func (c *Config) setDefaults(workingDir, dataDir string) {
	if c.Options == nil {
		c.Options = &Options{}
	}
	if c.Options.TUI == nil {
		c.Options.TUI = &TUIOptions{}
	}
	if len(c.Options.GlobalContextPaths) == 0 {
		tigerAgentConfigDir := filepath.Dir(GlobalConfig())
		c.Options.GlobalContextPaths = []string{
			filepath.Join(tigerAgentConfigDir, "TIGERAGENT.md"),
			filepath.Join(filepath.Dir(tigerAgentConfigDir), "AGENTS.md"),
		}
	}
	slices.Sort(c.Options.GlobalContextPaths)
	c.Options.GlobalContextPaths = slices.Compact(c.Options.GlobalContextPaths)

	// Deterministic facts on summaries are on unless explicitly disabled: the
	// block is code-extracted and bounded, and it is what keeps paths and
	// commit hashes out of the model's paraphrase.
	assignIfNil(&c.Options.FactBlock, true)

	if dataDir != "" {
		c.Options.DataDirectory = dataDir
	} else if c.Options.DataDirectory == "" {
		if path, ok := fsext.LookupClosestBounded(workingDir, projectBoundary(workingDir), defaultDataDirectory); ok {
			c.Options.DataDirectory = path
		} else {
			c.Options.DataDirectory = filepath.Join(workingDir, defaultDataDirectory)
		}
	}
	c.Options.DataDirectory = filepath.Clean(filepathext.SmartJoin(workingDir, c.Options.DataDirectory))
	if c.Providers == nil {
		c.Providers = csync.NewMap[string, ProviderConfig]()
	}
	// ActiveModel defaults to the local provider (see resolveActiveModel);
	// RecentModels is a nil slice until the first model is selected.
	if c.MCP == nil {
		c.MCP = make(map[string]MCPConfig)
	}
	if c.LSP == nil {
		c.LSP = make(map[string]LSPConfig)
	}

	// Apply defaults to LSP configurations
	c.applyLSPDefaults()

	// Add the default context paths if they are not already present
	c.Options.ContextPaths = append(slices.Clone(defaultContextPaths), c.Options.ContextPaths...)

	slices.Sort(c.Options.ContextPaths)
	c.Options.ContextPaths = slices.Compact(c.Options.ContextPaths)

	// Add the default skills directories if not already present.
	for _, dir := range GlobalSkillsDirs() {
		if !slices.Contains(c.Options.SkillsPaths, dir) {
			c.Options.SkillsPaths = append(c.Options.SkillsPaths, dir)
		}
	}

	// Project specific skills dirs.
	c.Options.SkillsPaths = append(c.Options.SkillsPaths, ProjectSkillsDir(workingDir)...)

	if str, ok := os.LookupEnv("TIGERAGENT_DISABLE_DEFAULT_PROVIDERS"); ok {
		c.Options.DisableDefaultProviders, _ = strconv.ParseBool(str)
	}

	if c.Options.Attribution == nil {
		c.Options.Attribution = &Attribution{
			TrailerStyle:  TrailerStyleAssistedBy,
			GeneratedWith: true,
		}
	} else if c.Options.Attribution.TrailerStyle == "" {
		// Migrate deprecated co_authored_by or apply default
		if c.Options.Attribution.CoAuthoredBy != nil {
			if *c.Options.Attribution.CoAuthoredBy {
				c.Options.Attribution.TrailerStyle = TrailerStyleCoAuthoredBy
			} else {
				c.Options.Attribution.TrailerStyle = TrailerStyleNone
			}
		} else {
			c.Options.Attribution.TrailerStyle = TrailerStyleAssistedBy
		}
	}

	c.Options.InitializeAs = cmp.Or(c.Options.InitializeAs, defaultInitializeAs)
}

// powernapDefaults caches the powernap default LSP server catalog. The
// catalog is static and immutable for the life of the process, but
// building it (NewManager + LoadDefaults) is expensive and was previously
// repeated on every config reload. We load it once and only ever read from
// it via GetServer, so a shared instance is safe.
var (
	powernapDefaultsOnce sync.Once
	powernapDefaults     *powernapConfig.Manager
)

func lspDefaultsManager() *powernapConfig.Manager {
	powernapDefaultsOnce.Do(func() {
		m := powernapConfig.NewManager()
		// LoadDefaults only fails on malformed embedded defaults, which
		// would be a build-time bug; treat the manager as usable either
		// way so a transient error never wedges config loading.
		_ = m.LoadDefaults()
		powernapDefaults = m
	})
	return powernapDefaults
}

// applyLSPDefaults applies default values from powernap to LSP configurations
func (c *Config) applyLSPDefaults() {
	// Reuse the process-wide default catalog; building it per reload was a
	// significant chunk of reload latency.
	configManager := lspDefaultsManager()

	// Apply defaults to each LSP configuration
	for name, cfg := range c.LSP {
		// Try to get defaults from powernap based on name or command name.
		base, ok := configManager.GetServer(name)
		if !ok {
			base, ok = configManager.GetServer(cfg.Command)
			if !ok {
				continue
			}
		}
		if cfg.Options == nil {
			cfg.Options = base.Settings
		}
		if cfg.InitOptions == nil {
			cfg.InitOptions = base.InitOptions
		}
		if len(cfg.FileTypes) == 0 {
			cfg.FileTypes = base.FileTypes
		}
		if len(cfg.RootMarkers) == 0 {
			cfg.RootMarkers = base.RootMarkers
		}
		cfg.Command = cmp.Or(cfg.Command, base.Command)
		if len(cfg.Args) == 0 {
			cfg.Args = base.Args
		}
		if len(cfg.Env) == 0 {
			cfg.Env = base.Environment
		}
		// Update the config in the map
		c.LSP[name] = cfg
	}
}

// defaultActiveModel returns the model to use when the user has not pinned a
// specific one. The default is always the local provider's first model,
// regardless of provider ID ordering (an injected provider such as "agnes"
// sorts before "local" alphabetically, so we must not rely on first-by-ID).
// Falls back to the first enabled provider's first model when local is absent.
func (c *Config) defaultActiveModel() (SelectedModel, error) {
	if c.Providers.Len() == 0 {
		return SelectedModel{}, fmt.Errorf("no providers configured, please configure at least one provider")
	}

	enabledProviders := c.EnabledProviders()
	slices.SortFunc(enabledProviders, func(a, b ProviderConfig) int {
		return strings.Compare(a.ID, b.ID)
	})
	if len(enabledProviders) == 0 {
		return SelectedModel{}, fmt.Errorf("no providers configured, please configure at least one provider")
	}

	for i := range enabledProviders {
		if enabledProviders[i].ID == "local" && len(enabledProviders[i].Models) > 0 {
			return SelectedModel{
				Provider: enabledProviders[i].ID,
				Model:    enabledProviders[i].Models[0].ID,
			}, nil
		}
	}

	providerConfig := enabledProviders[0]
	if len(providerConfig.Models) == 0 {
		return SelectedModel{}, fmt.Errorf("provider %s has no models configured", providerConfig.ID)
	}
	return SelectedModel{
		Provider: providerConfig.ID,
		Model:    providerConfig.Models[0].ID,
	}, nil
}

// resolveActiveModel validates the user's configured active model against the
// provider catalog, falling back to the default (local) model when it is unset
// or invalid. It is pure resolution logic: it does not mutate the store or
// touch disk. The caller assigns the result to c.ActiveModel and persists any
// fallback correction as appropriate.
func resolveActiveModel(cfg *Config) (SelectedModel, bool, error) {
	defaultModel, derr := cfg.defaultActiveModel()
	if derr != nil {
		return SelectedModel{}, false, fmt.Errorf("failed to select default model: %w", derr)
	}

	active := defaultModel
	fallback := false

	if cfg.ActiveModel.Model != "" {
		if m := cfg.GetModel(cfg.ActiveModel.Provider, cfg.ActiveModel.Model); m != nil {
			active = cfg.ActiveModel
		} else {
			fallback = true
			active = defaultModel
		}
	}
	return active, fallback, nil
}

// lookupConfigs searches config files starting at cwd and walking up
// through the current project. The upward walk stops at the git
// working tree root when one can be detected, otherwise at cwd itself,
// so an unrelated tigerAgent.json placed above the project is never picked
// up. Global user-level config locations are always included
// regardless of the boundary.
func lookupConfigs(cwd string) []string {
	// prepend default config paths
	// Skip GlobalConfigData when it resolves to the same file as GlobalConfig
	// (e.g. macOS, where TIGERAGENT_GLOBAL_DATA is pointed at ~/.config/tigerAgent):
	// loading the same file twice self-merges it, and go-jsons concatenates
	// arrays, so every provider's models list ends up duplicated.
	configPaths := []string{GlobalConfig()}
	if data := GlobalConfigData(); data != GlobalConfig() {
		configPaths = append(configPaths, data)
	}

	configNames := []string{appName + ".json", "." + appName + ".json"}

	foundConfigs, err := fsext.LookupBounded(cwd, projectBoundary(cwd), configNames...)
	if err != nil {
		// returns at least default configs
		return dedupeConfigPaths(configPaths)
	}

	// reverse order so last config has more priority
	slices.Reverse(foundConfigs)

	return dedupeConfigPaths(append(configPaths, foundConfigs...))
}

// dedupeConfigPaths drops files that resolve to one already listed, keeping the
// first occurrence (and therefore the existing precedence order).
//
// The server's meta-workspace has workingDir == the directory of
// GlobalConfigData(), so the data config is both prepended explicitly and found
// again by the upward walk. go-jsons concatenates arrays when merging, so a
// self-merge duplicates every list entry: the desktop work directory picker
// showed the same path twice (work_directories), and hooks/models would double
// as well.
func dedupeConfigPaths(paths []string) []string {
	seen := make(map[string]struct{}, len(paths))
	out := make([]string, 0, len(paths))
	for _, path := range paths {
		key := path
		if abs, err := filepath.Abs(path); err == nil {
			key = abs
		}
		// Symlinked spellings of the same file must collapse too.
		if real, err := filepath.EvalSymlinks(key); err == nil {
			key = real
		}
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, path)
	}
	return out
}

func loadFromConfigPaths(configPaths []string) (*Config, []string, error) {
	var configs [][]byte
	var loaded []string

	for _, path := range configPaths {
		data, err := os.ReadFile(path)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return nil, nil, fmt.Errorf("failed to open config file %s: %w", path, err)
		}
		if len(data) == 0 {
			continue
		}
		if !json.Valid(data) {
			return nil, nil, fmt.Errorf("invalid JSON in config file %s", path)
		}
		configs = append(configs, data)
		loaded = append(loaded, path)
	}

	cfg, err := loadFromBytes(configs)
	if err != nil {
		return nil, nil, err
	}
	return cfg, loaded, nil
}

func loadFromBytes(configs [][]byte) (*Config, error) {
	if len(configs) == 0 {
		return &Config{}, nil
	}

	data, err := jsons.Merge(configs)
	if err != nil {
		return nil, err
	}
	var config Config
	if err := json.Unmarshal(data, &config); err != nil {
		return nil, err
	}
	return &config, nil
}

func hasAWSCredentials(env env.Env) bool {
	if env.Get("AWS_BEARER_TOKEN_BEDROCK") != "" {
		return true
	}

	if env.Get("AWS_ACCESS_KEY_ID") != "" && env.Get("AWS_SECRET_ACCESS_KEY") != "" {
		return true
	}

	if env.Get("AWS_PROFILE") != "" || env.Get("AWS_DEFAULT_PROFILE") != "" {
		return true
	}

	if env.Get("AWS_REGION") != "" || env.Get("AWS_DEFAULT_REGION") != "" {
		return true
	}

	if env.Get("AWS_CONTAINER_CREDENTIALS_RELATIVE_URI") != "" ||
		env.Get("AWS_CONTAINER_CREDENTIALS_FULL_URI") != "" {
		return true
	}

	// File-based credential discovery requires filesystem stats, so do it
	// last and skip it under test. Checking testing.Testing() before the
	// os.Stat call (rather than after, in the && tail) ensures the syscall
	// is never issued during tests, where it otherwise ran unconditionally
	// and only had its result discarded.
	if testing.Testing() {
		return false
	}
	if _, err := os.Stat(filepath.Join(home.Dir(), ".aws/credentials")); err == nil {
		return true
	}
	if _, err := os.Stat(filepath.Join(home.Dir(), ".aws/login")); err == nil {
		return true
	}

	return false
}

// removeLegacyWorkDirectories 删除 tigerAgent.json 里历史遗留的
// options.work_directories。
//
// 工作目录现在只有一份数据源：ADM 桌面端自己 config.json 的 agent_workdirs
// （Rust 侧读写，前端经 get_workdirs / add_workdir / remove_workdir /
// set_default_workdir 访问）。tigerAgent.json 里的副本是早期从 projects.json
// 迁移进来的，没有任何读取方，留着只会和 agent_workdirs 逐渐跑偏。
//
// 与 migrateDisableNotifications 同样的"清理型迁移"写法：字段不存在即 no-op，
// 失败只记日志，不影响启动。
func removeLegacyWorkDirectories() {
	const legacyKey = "options.work_directories"

	dataConfig := GlobalConfigData()
	data, err := os.ReadFile(dataConfig)
	if err != nil {
		// 配置文件还不存在 —— 无历史字段可清。
		return
	}
	if !gjson.GetBytes(data, legacyKey).Exists() {
		return
	}

	updated, err := sjson.Delete(string(data), legacyKey)
	if err != nil {
		slog.Warn("Failed to remove legacy work_directories from config", "path", dataConfig, "error", err)
		return
	}

	if err := atomicWriteFile(dataConfig, []byte(updated), 0o600); err != nil {
		slog.Warn("Failed to write config after removing legacy work_directories", "path", dataConfig, "error", err)
		return
	}
	slog.Info("Removed legacy options.work_directories; agent workdirs are owned by the desktop app config", "path", dataConfig)
}

// migrateDisableNotifications migrates the deprecated disable_notifications
// field to notification_style. It checks both the user config (~/.config) and
// data config (~/.local) files. If disable_notifications is true, it sets
// notification_style to "disabled" in the data file. Regardless of value, it
// removes disable_notifications from any file that contains it.
func migrateDisableNotifications() {
	globalConfig := GlobalConfig()
	dataConfig := GlobalConfigData()

	var wasDisabled bool
	filesToClean := []string{}

	for _, path := range []string{globalConfig, dataConfig} {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		if gjson.Get(string(data), "options.disable_notifications").Exists() {
			filesToClean = append(filesToClean, path)
			if gjson.Get(string(data), "options.disable_notifications").Bool() {
				wasDisabled = true
			}
		}
	}

	if len(filesToClean) == 0 {
		return
	}

	// If notifications were disabled, persist the equivalent notification_style.
	if wasDisabled {
		data, err := os.ReadFile(dataConfig)
		if err == nil {
			if !gjson.Get(string(data), "options.notification_style").Exists() {
				updated, err := sjson.Set(string(data), "options.notification_style", "disabled")
				if err == nil {
					if err := atomicWriteFile(dataConfig, []byte(updated), 0o600); err != nil {
						slog.Warn("Failed to migrate disable_notifications to notification_style", "error", err)
					} else {
						slog.Info("Migrated disable_notifications: true to notification_style: disabled")
					}
				}
			}
		}
	}

	// Remove disable_notifications from all files that contain it.
	for _, path := range filesToClean {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		updated, err := sjson.Delete(string(data), "options.disable_notifications")
		if err != nil {
			slog.Warn("Failed to remove deprecated disable_notifications field", "path", path, "error", err)
			continue
		}
		if err := atomicWriteFile(path, []byte(updated), 0o600); err != nil {
			slog.Warn("Failed to write migrated config", "path", path, "error", err)
		}
	}
}

// GlobalConfig returns the global configuration file path for the application.
func GlobalConfig() string {
	if tigerAgentGlobal := os.Getenv("TIGERAGENT_GLOBAL_CONFIG"); tigerAgentGlobal != "" {
		return filepath.Join(tigerAgentGlobal, fmt.Sprintf("%s.json", appName))
	}
	return filepath.Join(home.Config(), appName, fmt.Sprintf("%s.json", appName))
}

// GlobalCacheDir returns the path to the global cache directory for the
// application.
func GlobalCacheDir() string {
	if tigerAgentCache := os.Getenv("TIGERAGENT_CACHE_DIR"); tigerAgentCache != "" {
		return tigerAgentCache
	}
	if xdgCacheHome := os.Getenv("XDG_CACHE_HOME"); xdgCacheHome != "" {
		return filepath.Join(xdgCacheHome, appName)
	}
	if runtime.GOOS == "windows" {
		localAppData := cmp.Or(
			os.Getenv("LOCALAPPDATA"),
			filepath.Join(os.Getenv("USERPROFILE"), "AppData", "Local"),
		)
		return filepath.Join(localAppData, appName, "cache")
	}
	return filepath.Join(home.Dir(), ".cache", appName)
}

// GlobalLogPath returns the path to the shared application log file. Every
// tigerAgent process (local mode, client, and server) writes to this file,
// which is reset at startup so it only reflects the latest run.
func GlobalLogPath() string {
	return filepath.Join(GlobalCacheDir(), "tigerAgent.log")
}

// ProjectConfigs returns list of current project configs paths.
func ProjectConfigs(cwd string) []string {
	return lookupConfigs(cwd)
}

// GlobalConfigData returns the path to the main data directory for the application.
// this config is used when the app overrides configurations instead of updating the global config.
func GlobalConfigData() string {
	if tigerAgentData := os.Getenv("TIGERAGENT_GLOBAL_DATA"); tigerAgentData != "" {
		return filepath.Join(tigerAgentData, fmt.Sprintf("%s.json", appName))
	}
	if xdgDataHome := os.Getenv("XDG_DATA_HOME"); xdgDataHome != "" {
		return filepath.Join(xdgDataHome, appName, fmt.Sprintf("%s.json", appName))
	}

	// return the path to the main data directory
	// for windows, it should be in `%LOCALAPPDATA%/tigerAgent/`
	// for linux and macOS, it should be in `$HOME/.local/share/tigerAgent/`
	if runtime.GOOS == "windows" {
		localAppData := cmp.Or(
			os.Getenv("LOCALAPPDATA"),
			filepath.Join(os.Getenv("USERPROFILE"), "AppData", "Local"),
		)
		return filepath.Join(localAppData, appName, fmt.Sprintf("%s.json", appName))
	}

	return filepath.Join(home.Dir(), ".local", "share", appName, fmt.Sprintf("%s.json", appName))
}

// GlobalWorkspaceDir returns the path to the global server workspace
// directory. This directory acts as a meta-workspace for the server
// process, giving it a real workingDir so that config loading, scoped
// writes, and provider resolution behave identically to project
// workspaces.
func GlobalWorkspaceDir() string {
	return filepath.Dir(GlobalConfigData())
}

func assignIfNil[T any](ptr **T, val T) {
	if *ptr == nil {
		*ptr = &val
	}
}

// worktreeRoot returns the absolute path of the git working tree root for
// dir, or the empty string if dir is not inside a working tree (bare
// repositories, missing git binary, plain directories, or any other
// failure mode). Linked worktrees and submodules each report their own
// top-level, which is what callers want when bounding lookups.
// worktreeRootCache memoizes the git worktree root per directory. The root
// is stable for the life of the process, so we avoid re-shelling out to
// "git rev-parse" on every config reload. Keyed by the requested dir; the
// value is the resolved root ("" when dir is not in a git worktree).
var worktreeRootCache sync.Map // map[string]string

func worktreeRoot(dir string) string {
	if cached, ok := worktreeRootCache.Load(dir); ok {
		return cached.(string)
	}
	root := computeWorktreeRoot(dir)
	worktreeRootCache.Store(dir, root)
	return root
}

func computeWorktreeRoot(dir string) string {
	cmd := exec.CommandContext(
		context.Background(),
		"git", "rev-parse", "--show-toplevel",
	)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	root := strings.TrimSpace(string(out))
	if root == "" {
		return ""
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return ""
	}
	return abs
}

// projectBoundary returns the directory at which an upward configuration
// search rooted at dir should stop. It is the git working tree root when
// one can be detected, otherwise dir itself. Returning dir as a
// fallback keeps tigerAgent from silently adopting state files placed above
// the current project.
func projectBoundary(dir string) string {
	if root := worktreeRoot(dir); root != "" {
		return root
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return dir
	}
	return abs
}

// GlobalSkillsDirs returns the default directories for Agent Skills.
// Skills in these directories are auto-discovered and their files can be read
// without permission prompts.
func GlobalSkillsDirs() []string {
	if tigerAgentSkills := os.Getenv("TIGERAGENT_SKILLS_DIR"); tigerAgentSkills != "" {
		return []string{tigerAgentSkills}
	}

	paths := []string{
		filepath.Join(home.Config(), appName, "skills"),
		filepath.Join(home.Config(), "agents", "skills"),
		// Per the Agent Skills spec, scan ~/.agents/skills
		filepath.Join(home.Dir(), ".agents", "skills"),
		filepath.Join(home.Dir(), ".claude", "skills"),
	}

	// On Windows, also load from app data on top of `$HOME/.config/tigerAgent`.
	// This is here mostly for backwards compatibility.
	if runtime.GOOS == "windows" {
		appData := cmp.Or(
			os.Getenv("LOCALAPPDATA"),
			filepath.Join(os.Getenv("USERPROFILE"), "AppData", "Local"),
		)
		paths = append(
			paths,
			filepath.Join(appData, appName, "skills"),
			filepath.Join(appData, "agents", "skills"),
		)
	}

	return paths
}

// projectSkillSubdirs lists the conventional subdirectories where
// project-level skills are discovered. Shared across working-dir and
// git-root lookups to prevent drift when a new convention is added.
var projectSkillSubdirs = []string{
	".agents/skills",
	".tigerAgent/skills",
	".claude/skills",
	".cursor/skills",
}

// ProjectSkillsDir returns the default project directories for which tigerAgent
// will look for skills. In addition to the working directory, it also
// checks the git working tree root so that monorepo-level skills are
// discovered when the user is inside a subdirectory.
// Working-directory paths come first so local skills take precedence
// over monorepo-level ones.
func ProjectSkillsDir(workingDir string) []string {
	dirs := make([]string, 0, len(projectSkillSubdirs)*2)
	for _, sub := range projectSkillSubdirs {
		dirs = append(dirs, filepath.Join(workingDir, sub))
	}

	// When the working directory is inside a git repository, also look at
	// the repository root so monorepo-level .agents/skills are found.
	if root := worktreeRoot(workingDir); root != "" && root != workingDir {
		for _, sub := range projectSkillSubdirs {
			dirs = append(dirs, filepath.Join(root, sub))
		}
	}

	return dirs
}

func isAppleTerminal() bool { return os.Getenv("TERM_PROGRAM") == "Apple_Terminal" }

// normalizeHookEvent maps user-provided event names to their canonical
// form. Matching is case-insensitive and accepts snake_case variants
// (e.g. "pre_tool_use" → "PreToolUse").
func normalizeHookEvent(name string) string {
	switch strings.ToLower(strings.ReplaceAll(name, "_", "")) {
	case "pretooluse":
		return "PreToolUse"
	default:
		return name
	}
}

// ValidateHooks normalizes event names and checks that every configured
// hook has a command and a syntactically valid matcher regex. Matcher
// compilation used for matching is owned by hooks.Runner; this function
// only validates up front so the user sees config errors at load time
// rather than on the first tool call.
func (c *Config) ValidateHooks() error {
	// Normalize event name keys.
	for event, eventHooks := range c.Hooks {
		canonical := normalizeHookEvent(event)
		if canonical != event {
			c.Hooks[canonical] = append(c.Hooks[canonical], eventHooks...)
			delete(c.Hooks, event)
		}
	}

	for event, eventHooks := range c.Hooks {
		for i, h := range eventHooks {
			if h.Command == "" {
				return fmt.Errorf("hook %s[%d]: command is required", event, i)
			}
			if h.Matcher == "" {
				continue
			}
			if _, err := regexp.Compile(h.Matcher); err != nil {
				return fmt.Errorf("hook %s[%d]: invalid matcher regex %q: %w", event, i, h.Matcher, err)
			}
		}
	}
	return nil
}

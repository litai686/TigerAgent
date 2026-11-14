package lsp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

// fixInstallTimeout bounds a single package-manager install (npm/cargo/gem
// downloads included). The caller (HTTP request) waits for the whole thing.
const fixInstallTimeout = 10 * time.Minute

// fixOutputLimit is how much trailing install output is kept for the caller;
// package managers like npm/cargo are chatty and the tail is what matters.
const fixOutputLimit = 3000

// FixCommand is one way to install a language server: program plus args,
// probed in order, with the first program found on PATH winning.
type FixCommand struct {
	Program  string
	Args     []string
	Requires string
}

// FixTarget describes one language server for the UI: how to install it when
// automatic installation is possible, otherwise a manual-install hint plus a
// documentation link.
type FixTarget struct {
	Name     string `json:"name"`
	Command  string `json:"command,omitempty"`
	Requires string `json:"requires,omitempty"`
	Hint     string `json:"hint,omitempty"`
	URL      string `json:"url,omitempty"`
}

// fixTable maps an LSP name to its install candidates. Commands live only
// here: clients send a server name, never a command, so the fix endpoint
// cannot be used to run arbitrary programs.
var fixTable = map[string][]FixCommand{
	"rust_analyzer": {{Program: "rustup", Args: []string{"component", "add", "rust-analyzer"}, Requires: "Rust 工具链 (rustup)"}},
	"gopls":         {{Program: "go", Args: []string{"install", "golang.org/x/tools/gopls@latest"}, Requires: "Go (go)"}},
	"vtsls":         {{Program: "npm", Args: []string{"install", "-g", "@vtsls/language-server", "typescript"}, Requires: "Node.js (npm)"}},
	"pyright": {
		{Program: "npm", Args: []string{"install", "-g", "pyright"}, Requires: "Node.js (npm)"},
		{Program: "pip", Args: []string{"install", "pyright"}, Requires: "Python (pip)"},
		{Program: "pip3", Args: []string{"install", "pyright"}, Requires: "Python (pip3)"},
	},
	"basedpyright": {
		{Program: "pip", Args: []string{"install", "basedpyright"}, Requires: "Python (pip)"},
		{Program: "pip3", Args: []string{"install", "basedpyright"}, Requires: "Python (pip3)"},
	},
	"pylsp": {
		{Program: "pip", Args: []string{"install", "python-lsp-server"}, Requires: "Python (pip)"},
		{Program: "pip3", Args: []string{"install", "python-lsp-server"}, Requires: "Python (pip3)"},
	},
	"bashls":       {{Program: "npm", Args: []string{"install", "-g", "bash-language-server"}, Requires: "Node.js (npm)"}},
	"svelte":       {{Program: "npm", Args: []string{"install", "-g", "svelte-language-server"}, Requires: "Node.js (npm)"}},
	"vue_ls":       {{Program: "npm", Args: []string{"install", "-g", "@vue/language-server"}, Requires: "Node.js (npm)"}},
	"intelephense": {{Program: "npm", Args: []string{"install", "-g", "intelephense"}, Requires: "Node.js (npm)"}},
	"dockerls":     {{Program: "npm", Args: []string{"install", "-g", "dockerfile-language-server-nodejs"}, Requires: "Node.js (npm)"}},
	"sqlls":        {{Program: "npm", Args: []string{"install", "-g", "sql-language-server"}, Requires: "Node.js (npm)"}},
	"emmet_ls":     {{Program: "npm", Args: []string{"install", "-g", "emmet-ls"}, Requires: "Node.js (npm)"}},
	"taplo": {
		{Program: "npm", Args: []string{"install", "-g", "@taplo/cli"}, Requires: "Node.js (npm)"},
		{Program: "cargo", Args: []string{"install", "taplo-cli"}, Requires: "Rust (cargo)"},
	},
	"texlab": {{Program: "cargo", Args: []string{"install", "texlab"}, Requires: "Rust (cargo)，编译需数分钟"}},
	"sqls":   {{Program: "go", Args: []string{"install", "github.com/sqls-server/sqls@latest"}, Requires: "Go (go)"}},
	"cmake": {
		{Program: "pip", Args: []string{"install", "cmake-language-server"}, Requires: "Python (pip)"},
		{Program: "pip3", Args: []string{"install", "cmake-language-server"}, Requires: "Python (pip3)"},
	},
	"solargraph": {{Program: "gem", Args: []string{"install", "solargraph"}, Requires: "Ruby (gem)"}},
}

// fixBins maps an LSP name to the binary that must be resolvable after
// installation. An install command can succeed while the binary stays
// invisible to the agent process (pip user-level Scripts, npm global prefix
// outside PATH), and that must be reported instead of pretended success.
var fixBins = map[string]string{
	"rust_analyzer": "rust-analyzer",
	"gopls":         "gopls",
	"vtsls":         "vtsls",
	"pyright":       "pyright-langserver",
	"basedpyright":  "basedpyright-langserver",
	"pylsp":         "pylsp",
	"bashls":        "bash-language-server",
	"svelte":        "svelteserver",
	"vue_ls":        "vue-language-server",
	"intelephense":  "intelephense",
	"dockerls":      "docker-langserver",
	"sqlls":         "sql-language-server",
	"emmet_ls":      "emmet-ls",
	"taplo":         "taplo",
	"texlab":        "texlab",
	"sqls":          "sqls",
	"cmake":         "cmake-language-server",
	"solargraph":    "solargraph",
}

// fixGuides lists servers without an automatic install path: binary
// distributions, system package managers or SDK-bundled servers. They are
// still reported by FixTargets so the UI can show a hint and a doc link.
var fixGuides = []FixTarget{
	{Name: "clangd", Hint: "winget install LLVM.LLVM / brew install llvm / apt install clangd", URL: "https://clangd.llvm.org/installation"},
	{Name: "lua_ls", Hint: "brew install lua-language-server / scoop install lua-language-server（或下载 GitHub Releases）", URL: "https://luals.github.io/"},
	{Name: "zls", Hint: "下载 GitHub Releases（版本需与 Zig 匹配）", URL: "https://github.com/zigtools/zls"},
	{Name: "dartls", Hint: "安装 Dart SDK 后自带 dart 分析器", URL: "https://dart.dev/get-dart"},
	{Name: "elixirls", Hint: "下载 GitHub Releases（需 Erlang/Elixir 环境）", URL: "https://github.com/elixir-lsp/elixir-ls"},
	{Name: "metals", Hint: "cs install metals（需先安装 coursier）", URL: "https://scalameta.org/metals/docs/editors/new-editor/"},
	{Name: "kotlin_language_server", Hint: "下载 GitHub Releases 并加入 PATH", URL: "https://github.com/fwcd/kotlin-language-server"},
	{Name: "omnisharp", Hint: "下载 GitHub Releases（或随 VS Code C# 扩展安装）", URL: "https://github.com/OmniSharp/omnisharp-roslyn"},
	{Name: "sourcekit", Hint: "macOS 随 Xcode 命令行工具提供", URL: "https://github.com/swiftlang/sourcekit-lsp"},
	{Name: "phpactor", Hint: "composer global require phpactor/phpactor", URL: "https://phpactor.readthedocs.io/"},
	{Name: "nil_ls", Hint: "nix profile install nixpkgs#nil", URL: "https://github.com/oxalica/nil"},
	{Name: "lemminx", Hint: "下载 GitHub Releases（需 Java 运行时）", URL: "https://github.com/eclipse-lemminx/lemminx"},
}

// fixInstallMu serializes installs: automatically triggered repairs can hit
// several servers at once (a .py file maps to pyright/pylsp/...), and
// concurrent package managers fight over the same global locks and caches.
var fixInstallMu sync.Mutex

// IsFixable reports whether the named server has an automatic install path.
func IsFixable(name string) bool {
	return len(fixTable[name]) > 0
}

// FixTargets returns every server the fix panel knows about, sorted by name:
// installable ones carry Command/Requires, the rest a Hint/URL.
func FixTargets() []FixTarget {
	out := make([]FixTarget, 0, len(fixTable)+len(fixGuides))
	seen := make(map[string]bool, len(fixTable)+len(fixGuides))

	for name, cmds := range fixTable {
		if len(cmds) == 0 {
			continue
		}
		first := cmds[0]
		out = append(out, FixTarget{
			Name:     name,
			Command:  strings.TrimSpace(first.Program + " " + strings.Join(first.Args, " ")),
			Requires: first.Requires,
		})
		seen[name] = true
	}
	for _, guide := range fixGuides {
		if seen[guide.Name] {
			continue
		}
		out = append(out, guide)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Fix installs the language server binary for name on the host running the
// server process and verifies the binary is visible on PATH afterwards.
// proxyURL, when non-empty, is exported as the standard proxy environment
// variables because every package manager honors them.
//
// It returns the trailing install output even on failure, so callers can
// surface the package manager's own error.
func Fix(ctx context.Context, name, proxyURL string) (string, error) {
	cmds, ok := fixTable[name]
	if !ok || len(cmds) == 0 {
		return "", fmt.Errorf("该语言服务器不支持自动安装: %s", name)
	}

	programPath, cmdDef, found := pickFixCommand(cmds)
	if !found {
		needs := make([]string, 0, len(cmds))
		for _, c := range cmds {
			needs = append(needs, c.Requires)
		}
		return "", fmt.Errorf("未检测到可用的安装方式（需要 %s），请先安装对应包管理器后重试", strings.Join(needs, " 或 "))
	}

	fixInstallMu.Lock()
	defer fixInstallMu.Unlock()

	runCtx, cancel := context.WithTimeout(ctx, fixInstallTimeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, programPath, cmdDef.Args...)
	cmd.Env = fixEnv(proxyURL)
	raw, err := cmd.CombinedOutput()
	output := truncateTail(string(raw), fixOutputLimit)

	if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
		return output, fmt.Errorf("安装超时（%s），请检查网络后重试", fixInstallTimeout)
	}
	if err != nil {
		detail := strings.TrimSpace(err.Error())
		if output != "" {
			detail += "：" + truncateTail(output, 500)
		}
		return output, fmt.Errorf("执行安装命令失败: %s", detail)
	}

	if bin := fixBins[name]; bin != "" {
		if _, lookErr := exec.LookPath(bin); lookErr != nil {
			msg := fmt.Sprintf("安装命令已执行成功，但 %s 不在 PATH 中，服务端看不到它", bin)
			if output != "" {
				msg += "；命令输出：" + truncateTail(output, 500)
			}
			return output, errors.New(msg)
		}
	}
	return output, nil
}

// pickFixCommand returns the first candidate whose program can be found.
func pickFixCommand(cmds []FixCommand) (string, FixCommand, bool) {
	for _, c := range cmds {
		if path, err := lookupProgram(c.Program); err == nil {
			return path, c, true
		}
	}
	return "", FixCommand{}, false
}

// lookupProgram finds the package manager binary. It looks on PATH first and
// then in the directories a GUI-launched process usually misses: the server is
// often started by the desktop app instead of a login shell, so a plain
// exec.LookPath would claim "no npm/pip/cargo" on machines that have them.
func lookupProgram(program string) (string, error) {
	if path, err := exec.LookPath(program); err == nil {
		return path, nil
	}
	exts := []string{""}
	if runtime.GOOS == "windows" {
		exts = windowsExecExts()
	}
	for _, dir := range fixSearchDirs() {
		for _, ext := range exts {
			candidate := filepath.Join(dir, program+ext)
			if info, err := os.Stat(candidate); err == nil && !info.IsDir() && isExecutable(info) {
				return candidate, nil
			}
		}
	}
	return "", fmt.Errorf("%s: %w", program, exec.ErrNotFound)
}

// fixSearchDirs lists PATH plus the per-user toolchain directories that GUI
// launches do not inherit (Homebrew, cargo, user-level pip/npm, nvm, ...).
func fixSearchDirs() []string {
	dirs := filepath.SplitList(os.Getenv("PATH"))
	if runtime.GOOS == "windows" {
		return dirs
	}
	if home, err := os.UserHomeDir(); err == nil {
		for _, rel := range []string{
			".cargo/bin", ".local/bin", "go/bin", ".volta/bin", ".bun/bin",
			".deno/bin", ".local/share/pnpm", "Library/pnpm",
		} {
			dirs = append(dirs, filepath.Join(home, filepath.FromSlash(rel)))
		}
		// nvm keeps one bin dir per Node version; node/npm and the packages
		// they install globally only exist there.
		if entries, err := os.ReadDir(filepath.Join(home, ".nvm", "versions", "node")); err == nil {
			versions := make([]string, 0, len(entries))
			for _, entry := range entries {
				if entry.IsDir() {
					versions = append(versions, entry.Name())
				}
			}
			sort.Strings(versions)
			for _, version := range versions {
				dirs = append(dirs, filepath.Join(home, ".nvm", "versions", "node", version, "bin"))
			}
		}
	}
	return append(dirs, "/opt/homebrew/bin", "/usr/local/bin", "/usr/bin", "/opt/local/bin", "/snap/bin")
}

// windowsExecExts expands PATHEXT so script-based package managers (npm.cmd,
// gem.cmd) are found the same way the shell would find them.
func windowsExecExts() []string {
	pathext := os.Getenv("PATHEXT")
	if pathext == "" {
		pathext = ".COM;.EXE;.BAT;.CMD"
	}
	exts := []string{}
	for _, ext := range strings.Split(pathext, ";") {
		if ext = strings.TrimSpace(ext); ext != "" {
			exts = append(exts, strings.ToLower(ext))
		}
	}
	return exts
}

func isExecutable(info os.FileInfo) bool {
	if runtime.GOOS == "windows" {
		return true
	}
	return info.Mode().Perm()&0o111 != 0
}

// fixEnv builds the child environment, appending proxy vars when configured.
func fixEnv(proxyURL string) []string {
	env := os.Environ()
	proxyURL = strings.TrimSpace(proxyURL)
	if proxyURL == "" {
		return env
	}
	for _, key := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"} {
		env = append(env, key+"="+proxyURL)
	}
	return env
}

// truncateTail keeps the last max characters of s, which is where package
// managers print the actual error.
func truncateTail(s string, max int) string {
	s = strings.TrimSpace(s)
	if max <= 0 || len(s) <= max {
		return s
	}
	// Cut on a rune boundary so the result stays valid UTF-8.
	cut := len(s) - max
	for cut < len(s) && !utf8Start(s[cut]) {
		cut++
	}
	return strings.TrimSpace(s[cut:])
}

func utf8Start(b byte) bool { return b&0xC0 != 0x80 }

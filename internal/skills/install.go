package skills

import (
	"archive/zip"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/tigerAgent/tigerAgent/internal/httpproxy"
)

// Install errors carry the same "[skill:<code>]" prefix the desktop frontend
// already branches on (see desktop/src/views/skills.js parseSkillError):
//   - exists  → prompt "overwrite?"
//   - invalid → show "格式不正确" with the rule that failed
var (
	ErrSkillExists  = errors.New("[skill:exists]")
	ErrSkillInvalid = errors.New("[skill:invalid]")
)

// Unpacking limits. The 50MB cap on the package itself says nothing about the
// unpacked size: a high-ratio archive would otherwise fill the server disk, and
// truncating an oversized entry silently installs a skill whose files are cut
// in half, so both limits fail the extraction instead.
const (
	maxZipEntries     = 2000
	maxExtractedBytes = 256 << 20
)

func skillInvalid(format string, args ...any) error {
	return fmt.Errorf("%w %s", ErrSkillInvalid, fmt.Sprintf(format, args...))
}

// Pack is a validated skill zip.
type Pack struct {
	// Name is the skill directory name (also SKILL.md frontmatter name).
	Name string
	// NeedsWrap is true when the zip has no single top-level directory: its
	// contents must be extracted into <dest>/<Name>/.
	NeedsWrap bool
	// Description comes from SKILL.md frontmatter.
	Description string
}

// IsValidSkillName enforces ^[a-zA-Z0-9]+(-[a-zA-Z0-9]+)*$.
func IsValidSkillName(s string) bool {
	if s == "" {
		return false
	}
	expectAlphaNum := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		if expectAlphaNum {
			if !isASCIIAlphaNum(c) {
				return false
			}
			expectAlphaNum = false
			continue
		}
		if c == '-' {
			if i+1 >= len(s) {
				return false
			}
			expectAlphaNum = true
			continue
		}
		if !isASCIIAlphaNum(c) {
			return false
		}
	}
	return !expectAlphaNum
}

func isASCIIAlphaNum(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}

// ParseFrontmatter extracts the YAML frontmatter of SKILL.md. It only needs
// to support what skill packages actually use: single-line values, indented
// continuation lines, inline comments and quoted values.
func ParseFrontmatter(content string) map[string]string {
	out := map[string]string{}
	lines := strings.Split(content, "\n")
	if len(lines) == 0 || strings.TrimSpace(lines[0]) != "---" {
		return out
	}
	key := ""
	value := ""
	flush := func() {
		if key != "" {
			out[key] = cleanYAMLValue(value)
		}
		key = ""
		value = ""
	}
	for _, line := range lines[1:] {
		trimmed := strings.TrimSpace(line)
		if trimmed == "---" {
			break
		}
		if colon := strings.Index(line, ":"); colon >= 0 {
			k := strings.TrimSpace(line[:colon])
			if isValidFrontmatterKey(k) {
				flush()
				key = k
				value = strings.TrimSpace(line[colon+1:])
				continue
			}
		}
		if key != "" {
			if value != "" {
				value += " "
			}
			value += trimmed
		}
	}
	flush()
	return out
}

func isValidFrontmatterKey(k string) bool {
	if k == "" {
		return false
	}
	for i := 0; i < len(k); i++ {
		c := k[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' {
			continue
		}
		return false
	}
	return true
}

func cleanYAMLValue(v string) string {
	v = strings.TrimSpace(v)
	if v == "" || strings.HasPrefix(v, "#") {
		return ""
	}
	if idx := strings.Index(v, " #"); idx >= 0 {
		v = strings.TrimSpace(v[:idx])
	}
	if len(v) >= 2 {
		first, last := v[0], v[len(v)-1]
		if (first == '"' && last == '"') || (first == '\'' && last == '\'') {
			return v[1 : len(v)-1]
		}
	}
	return v
}

// ValidateZip checks a skill package against rules 1-6 of the skill manifest
// spec: valid zip, safe paths, single top-level directory (or root SKILL.md),
// readable frontmatter with name/description, matching names and length caps.
func ValidateZip(zipPath string) (Pack, error) {
	archive, err := zip.OpenReader(zipPath)
	if err != nil {
		return Pack{}, skillInvalid("规则 1 未通过 — 文件不是有效的 zip 包: %v", err)
	}
	defer archive.Close()

	var topDirs []string
	rootSkillContent := ""
	for _, entry := range archive.File {
		raw := entry.Name
		if strings.HasPrefix(raw, "__MACOSX") || strings.HasSuffix(raw, ".DS_Store") {
			continue
		}
		if _, err := safeZipName(raw); err != nil {
			return Pack{}, skillInvalid("规则 6 未通过 — 包内存在非法路径（../ 或绝对路径）")
		}
		comps := strings.Split(strings.TrimSuffix(raw, "/"), "/")
		if len(comps) == 1 {
			if comps[0] == "SKILL.md" && !entry.FileInfo().IsDir() {
				content, err := readZipFile(entry)
				if err != nil {
					return Pack{}, skillInvalid("规则 3 未通过 — 读取 SKILL.md 失败: %v", err)
				}
				rootSkillContent = content
			}
			continue
		}
		if !containsString(topDirs, comps[0]) {
			topDirs = append(topDirs, comps[0])
		}
	}

	var name string
	var needsWrap bool
	var frontmatter map[string]string
	if rootSkillContent != "" {
		fm := ParseFrontmatter(rootSkillContent)
		fmName := strings.TrimSpace(fm["name"])
		if fmName == "" {
			return Pack{}, skillInvalid("规则 4 未通过 — SKILL.md frontmatter 缺少 name 字段")
		}
		name = fmName
		needsWrap = true
		frontmatter = fm
	} else {
		if len(topDirs) != 1 {
			return Pack{}, skillInvalid("规则 1 未通过 — zip 根目录必须唯一（当前 %d 个顶层目录）", len(topDirs))
		}
		name = topDirs[0]
		needsWrap = false
		content, err := readZipEntry(archive, name+"/SKILL.md")
		if err != nil {
			return Pack{}, skillInvalid("规则 3 未通过 — 缺少 %s/SKILL.md", name)
		}
		frontmatter = ParseFrontmatter(content)
	}

	if !IsValidSkillName(name) {
		return Pack{}, skillInvalid("规则 2 未通过 — 目录名「%s」不符合命名规则（仅允许字母/数字/连字符）", name)
	}

	fmName := strings.TrimSpace(frontmatter["name"])
	description := strings.TrimSpace(frontmatter["description"])
	if fmName == "" {
		return Pack{}, skillInvalid("规则 4 未通过 — SKILL.md frontmatter 缺少 name 字段")
	}
	if description == "" {
		return Pack{}, skillInvalid("规则 4 未通过 — SKILL.md frontmatter 缺少 description 字段")
	}
	if !needsWrap && fmName != name {
		return Pack{}, skillInvalid("规则 4 未通过 — frontmatter 的 name（%s）与目录名（%s）不一致", fmName, name)
	}
	if len([]rune(fmName)) > 64 {
		return Pack{}, skillInvalid("规则 5 未通过 — name 超过 64 字符")
	}
	if len([]rune(description)) > 1024 {
		return Pack{}, skillInvalid("规则 5 未通过 — description 超过 1024 字符")
	}
	return Pack{Name: name, NeedsWrap: needsWrap, Description: description}, nil
}

func readZipEntry(archive *zip.ReadCloser, name string) (string, error) {
	for _, entry := range archive.File {
		if entry.Name == name {
			return readZipFile(entry)
		}
	}
	return "", fmt.Errorf("entry %s not found", name)
}

func readZipFile(entry *zip.File) (string, error) {
	rc, err := entry.Open()
	if err != nil {
		return "", err
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, 1<<20))
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// safeZipName rejects absolute paths and ".." components (zip-slip).
func safeZipName(raw string) (string, error) {
	cleaned := strings.ReplaceAll(raw, "\\", "/")
	if strings.HasPrefix(cleaned, "/") {
		return "", fmt.Errorf("absolute path")
	}
	parts := strings.Split(cleaned, "/")
	for _, part := range parts {
		if part == ".." {
			return "", fmt.Errorf("path traversal")
		}
	}
	return cleaned, nil
}

// InstallZip validates and installs a skill package into skillsRoot. When
// expectedName is non-empty it must match the pack's name (store install).
// Installation is staged and renamed into place so a failure never leaves a
// half-written skill directory behind.
func InstallZip(zipPath, skillsRoot, expectedName string, overwrite bool) (string, string, error) {
	pack, err := ValidateZip(zipPath)
	if err != nil {
		return "", "", err
	}
	if expectedName != "" && expectedName != pack.Name {
		return "", "", skillInvalid("规则 4 未通过 — 商店名「%s」与包内目录名「%s」不一致", expectedName, pack.Name)
	}
	if err := os.MkdirAll(skillsRoot, 0o755); err != nil {
		return "", "", fmt.Errorf("创建技能目录失败: %w", err)
	}
	finalDir := filepath.Join(skillsRoot, pack.Name)
	if _, err := os.Stat(finalDir); err == nil && !overwrite {
		return "", pack.Name, fmt.Errorf("%w 已存在，是否覆盖？", ErrSkillExists)
	}

	staging := filepath.Join(skillsRoot, fmt.Sprintf(".agent_skill_tmp_%d_%s", os.Getpid(), pack.Name))
	_ = os.RemoveAll(staging)
	if err := os.MkdirAll(staging, 0o755); err != nil {
		return "", pack.Name, fmt.Errorf("创建暂存目录失败: %w", err)
	}
	wrap := ""
	if pack.NeedsWrap {
		wrap = pack.Name
	}
	if err := extractZip(zipPath, staging, wrap); err != nil {
		_ = os.RemoveAll(staging)
		return "", pack.Name, err
	}
	if overwrite {
		_ = os.RemoveAll(finalDir)
	}
	contentDir := filepath.Join(staging, pack.Name)
	if info, err := os.Stat(contentDir); err != nil || !info.IsDir() {
		_ = os.RemoveAll(staging)
		return "", pack.Name, fmt.Errorf("解压失败: 未找到技能目录「%s」", pack.Name)
	}
	if err := os.Rename(contentDir, finalDir); err != nil {
		_ = os.RemoveAll(staging)
		return "", pack.Name, fmt.Errorf("移动到目标目录失败: %w", err)
	}
	_ = os.RemoveAll(staging)
	return finalDir, pack.Name, nil
}

// extractZip writes the archive contents under destRoot, optionally wrapping
// everything in <destRoot>/<wrap>. Symlinks are skipped: a skill package has
// no business creating them on the server host.
func extractZip(zipPath, destRoot, wrap string) error {
	archive, err := zip.OpenReader(zipPath)
	if err != nil {
		return fmt.Errorf("解析 zip 文件失败: %w", err)
	}
	defer archive.Close()

	destAbs, err := filepath.Abs(destRoot)
	if err != nil {
		return err
	}
	files := 0
	var extracted int64
	for _, entry := range archive.File {
		if entry.FileInfo().IsDir() {
			continue
		}
		if entry.Mode()&os.ModeSymlink != 0 {
			continue
		}
		raw := entry.Name
		if strings.HasPrefix(raw, "__MACOSX") || strings.HasSuffix(raw, ".DS_Store") {
			continue
		}
		files++
		if files > maxZipEntries {
			return fmt.Errorf("解压失败: 包内文件数超过上限 %d", maxZipEntries)
		}
		safe, err := safeZipName(raw)
		if err != nil {
			return fmt.Errorf("解压失败: 包内存在非法路径")
		}
		target := filepath.Join(destRoot, filepath.FromSlash(safe))
		if wrap != "" {
			target = filepath.Join(destRoot, wrap, filepath.FromSlash(safe))
		}
		targetAbs, err := filepath.Abs(target)
		if err != nil || !strings.HasPrefix(targetAbs, destAbs+string(os.PathSeparator)) {
			return fmt.Errorf("解压失败: 路径越界 %s", raw)
		}
		if err := os.MkdirAll(filepath.Dir(targetAbs), 0o755); err != nil {
			return fmt.Errorf("创建目录失败: %w", err)
		}
		written, err := writeZipFile(entry, targetAbs, maxExtractedBytes-extracted)
		if err != nil {
			return err
		}
		extracted += written
	}
	return nil
}

// writeZipFile writes one archive entry to dest and returns the bytes written.
// remaining is the archive-wide budget left: exceeding it fails the extraction
// rather than truncating the file, so a half-written SKILL.md can never be
// installed as if it were complete.
func writeZipFile(entry *zip.File, dest string, remaining int64) (int64, error) {
	rc, err := entry.Open()
	if err != nil {
		return 0, fmt.Errorf("读取 zip 条目失败: %w", err)
	}
	defer rc.Close()
	out, err := os.OpenFile(dest, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return 0, fmt.Errorf("创建文件失败: %w", err)
	}
	written, copyErr := io.Copy(out, io.LimitReader(rc, remaining+1))
	if closeErr := out.Close(); copyErr == nil {
		copyErr = closeErr
	}
	if copyErr != nil {
		return written, fmt.Errorf("写入文件失败: %w", copyErr)
	}
	if written > remaining {
		return written, fmt.Errorf("解压失败: 解压后体积超过上限 %dMB", maxExtractedBytes>>20)
	}
	return written, nil
}

// InstallFromURL downloads a skill package (through the configured proxy) and
// installs it. The temporary file is always removed.
func InstallFromURL(ctx context.Context, rawURL, skillsRoot, expectedName string, overwrite bool) (string, string, error) {
	tmp, err := os.CreateTemp("", "tigeragent-skill-*.zip")
	if err != nil {
		return "", "", fmt.Errorf("创建临时文件失败: %w", err)
	}
	tmpPath := tmp.Name()
	tmp.Close()
	defer os.Remove(tmpPath)

	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = httpproxy.ProxyFunc()
	client := &http.Client{Transport: transport, Timeout: 300 * time.Second}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", "", fmt.Errorf("下载技能包失败: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", "", fmt.Errorf("下载技能包失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", "", fmt.Errorf("下载技能包失败: HTTP %d", resp.StatusCode)
	}
	out, err := os.OpenFile(tmpPath, os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return "", "", fmt.Errorf("写入临时文件失败: %w", err)
	}
	written, copyErr := io.Copy(out, io.LimitReader(resp.Body, 50<<20+1))
	out.Close()
	if copyErr != nil {
		return "", "", fmt.Errorf("下载技能包失败: %w", copyErr)
	}
	if written > 50<<20 {
		return "", "", skillInvalid("技能包过大（最大 50MB）")
	}
	return InstallZip(tmpPath, skillsRoot, expectedName, overwrite)
}

// Uninstall removes skillName from every provided root. It reports whether at
// least one directory was removed.
func Uninstall(roots []string, name string) (bool, error) {
	if !IsValidSkillName(name) {
		return false, fmt.Errorf("无效的技能名称")
	}
	removed := false
	for _, root := range roots {
		target := filepath.Join(root, name)
		if _, err := os.Stat(target); err != nil {
			continue
		}
		if err := os.RemoveAll(target); err != nil {
			return removed, fmt.Errorf("删除技能目录失败: %w", err)
		}
		removed = true
	}
	return removed, nil
}

// InstalledSkill is one entry of the "my skills" scan, shaped exactly like
// the desktop's InstalledSkill struct (content_base64 included).
type InstalledSkill struct {
	Name          string `json:"name"`
	Path          string `json:"path"`
	Source        string `json:"source"`
	Description   string `json:"description"`
	UserInvocable bool   `json:"user_invocable"`
	ContentBase64 string `json:"content_base64"`
}

// ScanRoots lists installed skills in the given roots. source is reported
// verbatim ("user" for global roots, "project" for the workspace root).
func ScanRoots(roots []string, source string) []InstalledSkill {
	out := []InstalledSkill{}
	for _, root := range roots {
		entries, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if !entry.IsDir() || !IsValidSkillName(entry.Name()) {
				continue
			}
			dir := filepath.Join(root, entry.Name())
			content, err := os.ReadFile(filepath.Join(dir, "SKILL.md"))
			if err != nil {
				continue
			}
			fm := ParseFrontmatter(string(content))
			userInvocable := true
			if v, ok := fm["user-invocable"]; ok {
				userInvocable = strings.EqualFold(strings.TrimSpace(v), "true")
			}
			out = append(out, InstalledSkill{
				Name:          entry.Name(),
				Path:          dir,
				Source:        source,
				Description:   fm["description"],
				UserInvocable: userInvocable,
				ContentBase64: base64.StdEncoding.EncodeToString(content),
			})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func containsString(list []string, value string) bool {
	for _, item := range list {
		if item == value {
			return true
		}
	}
	return false
}

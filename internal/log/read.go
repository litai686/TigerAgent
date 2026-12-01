package log

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync/atomic"
	"time"
)

var desktopLogPath atomic.Value

// SetDesktopLog records the path registered by the desktop client. The
// admAgent_logs tool and `admAgent logs --source desktop` run inside the server
// process, where ADM_DESKTOP_LOG is normally absent for a reused server.
func SetDesktopLog(path string) {
	if path != "" {
		desktopLogPath.Store(path)
	}
}

type Filter struct {
	Since, Until                        time.Time
	MinLevel                            string
	Events                              []string
	Session, Run, Turn, Boot, Req, Grep string
	WS                                  string
	Source                              string
	All                                 bool
}
type ReadReport struct {
	Scanned        int64            `json:"scanned"`
	Skipped        int              `json:"skipped"`
	Missing        []string         `json:"missing_sources"`
	Legacy         int              `json:"legacy_lines"`
	ClockUncertain bool             `json:"clock_uncertain"`
	Entries        []map[string]any `json:"-"`
}

func DesktopLogPath() string {
	if p, _ := desktopLogPath.Load().(string); p != "" {
		return p
	}
	if p := os.Getenv("ADM_DESKTOP_LOG"); p != "" {
		return p
	}
	if dir := os.Getenv("ADM_LOG_DIR"); dir != "" {
		return filepath.Join(dir, "adm-desktop.jsonl")
	}
	home, _ := os.UserHomeDir()
	switch runtime.GOOS {
	case "windows":
		base := os.Getenv("LOCALAPPDATA")
		if base == "" {
			base = filepath.Join(home, "AppData", "Local")
		}
		return filepath.Join(base, "ADM", "logs", "adm-desktop.jsonl")
	case "darwin":
		return filepath.Join(home, "Library", "Application Support", "com.adm.admapp", "logs", "adm-desktop.jsonl")
	default:
		return filepath.Join(home, ".local", "share", "com.adm.admapp", "logs", "adm-desktop.jsonl")
	}
}

func SourcePaths(source, dir string) []string {
	server := filepath.Join(dir, "admAgent.jsonl")
	desktop := DesktopLogPath()
	switch source {
	case "server":
		return []string{server}
	case "desktop":
		return []string{desktop}
	case "sidecar":
		return []string{server, desktop}
	case "panic":
		return []string{server, desktop}
	case "payload":
		return []string{server, desktop}
	default:
		return []string{server, desktop}
	}
}

func ReadFiles(paths []string, filter Filter, maxBytes int64) (ReadReport, error) {
	report := ReadReport{}
	for _, path := range paths {
		info, err := os.Stat(path)
		if os.IsNotExist(err) {
			replacement := ""
			for _, candidate := range legacyCandidates(path) {
				if _, statErr := os.Stat(candidate); statErr == nil {
					replacement = candidate
					break
				}
			}
			if replacement == "" {
				report.Missing = append(report.Missing, path)
				continue
			}
			path = replacement
			info, err = os.Stat(path)
		}
		if err != nil {
			return report, err
		}
		if info.IsDir() {
			continue
		}
		start := max(int64(0), info.Size()-maxBytes)
		report.Scanned += info.Size() - start
		f, err := os.Open(path)
		if err != nil {
			return report, err
		}
		if _, err = f.Seek(start, io.SeekStart); err != nil {
			f.Close()
			return report, err
		}
		scanner := bufio.NewScanner(f)
		scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
		first := true
		for scanner.Scan() {
			line := scanner.Bytes()
			if first && start > 0 {
				first = false
				continue
			}
			entry, legacy, ok := parseEntry(line, path)
			if !ok {
				report.Skipped++
				continue
			}
			if legacy {
				report.Legacy++
			}
			if !filter.Match(entry) {
				report.Skipped++
				continue
			}
			report.Entries = append(report.Entries, entry)
		}
		err = scanner.Err()
		f.Close()
		if err != nil {
			return report, err
		}
	}
	sort.SliceStable(report.Entries, func(i, j int) bool { return timestamp(report.Entries[i]) < timestamp(report.Entries[j]) })
	return report, nil
}

func legacyCandidates(path string) []string {
	home, _ := os.UserHomeDir()
	if filepath.Base(path) == "admAgent.jsonl" {
		if runtime.GOOS == "windows" {
			base := os.Getenv("LOCALAPPDATA")
			if base == "" {
				base = filepath.Join(home, "AppData", "Local")
			}
			return []string{filepath.Join(base, "admAgent", "cache", "admAgent.log"), filepath.Join(base, "admAgent", "cache", "admAgent-panic.log")}
		}
		return []string{filepath.Join(home, ".cache", "admAgent", "admAgent.log"), filepath.Join(home, ".cache", "admAgent", "admAgent-panic.log")}
	}
	if filepath.Base(path) == "adm-desktop.jsonl" {
		if runtime.GOOS == "windows" {
			base := os.Getenv("LOCALAPPDATA")
			if base == "" {
				base = filepath.Join(home, "AppData", "Local")
			}
			return []string{filepath.Join(base, "ADM", "adm_api_debug.log")}
		}
		if runtime.GOOS == "darwin" {
			return []string{filepath.Join(home, "Library", "Application Support", "com.adm.admapp", "adm_api_debug.log")}
		}
		return []string{filepath.Join(home, ".local", "share", "com.adm.admapp", "adm_api_debug.log")}
	}
	return nil
}

func parseEntry(line []byte, path string) (map[string]any, bool, bool) {
	var entry map[string]any
	if json.Unmarshal(line, &entry) == nil && entry != nil {
		if _, ok := entry["evt"]; ok {
			return entry, false, true
		}
		if _, ok := entry["time"]; ok {
			entry["ts"] = entry["time"]
			entry["lvl"] = strings.ToLower(fmt.Sprint(entry["level"]))
			entry["evt"] = "legacy.log"
			return entry, true, true
		}
	}
	text := strings.TrimSpace(string(line))
	if text == "" {
		return nil, false, false
	}
	now := time.Now()
	return map[string]any{"v": 1, "ts": now.Format(time.RFC3339Nano), "ts_ms": now.UnixMilli(), "lvl": "info", "proc": "legacy", "origin": "legacy", "comp": "legacy", "evt": "raw.line", "msg": "Legacy text log", "excerpt": RedactString(text), "sensitive": true, "file": path}, true, true
}

func timestamp(e map[string]any) int64 {
	if n, ok := e["ts_ms"].(int64); ok {
		return n
	}
	if n, ok := e["ts_ms"].(float64); ok {
		return int64(n)
	}
	if ts, ok := e["ts"].(string); ok {
		if t, err := time.Parse(time.RFC3339Nano, ts); err == nil {
			return t.UnixMilli()
		}
	}
	return 0
}
func (f Filter) Match(e map[string]any) bool {
	ts := timestamp(e)
	if !f.Since.IsZero() && ts < f.Since.UnixMilli() {
		return false
	}
	if !f.Until.IsZero() && ts > f.Until.UnixMilli() {
		return false
	}
	lvl := strings.ToLower(fmt.Sprint(e["lvl"]))
	if f.MinLevel != "" && !IsLevelAtLeast(lvl, f.MinLevel) {
		return false
	}
	evt := fmt.Sprint(e["evt"])
	if len(f.Events) > 0 && !matchAny(evt, f.Events) {
		return false
	}
	tr, _ := e["trace"].(map[string]any)
	for key, want := range map[string]string{"ws": f.WS, "session": f.Session, "run": f.Run, "turn": f.Turn, "req": f.Req} {
		if want != "" && fmt.Sprint(tr[key]) != want {
			return false
		}
	}
	if f.Boot != "" && fmt.Sprint(e["boot"]) != f.Boot {
		return false
	}
	sensitive, _ := e["sensitive"].(bool)
	if !f.All {
		switch f.Source {
		case "payload":
			if evt != "llm.payload" && evt != "raw.payload" {
				return false
			}
		case "sidecar":
			if evt != "raw.line" && evt != "raw.payload" {
				return false
			}
		case "panic":
			if evt != "proc.panic" && evt != "http.panic" {
				return false
			}
		default:
			if evt == "raw.line" || evt == "raw.payload" || evt == "llm.payload" {
				return false
			}
			if sensitive && evt != "proc.panic" && evt != "http.panic" && evt != "ui.error" {
				return false
			}
		}
	}
	if f.Grep != "" && !strings.Contains(strings.ToLower(fmt.Sprint(e)), strings.ToLower(f.Grep)) {
		return false
	}
	return true
}
func matchAny(value string, patterns []string) bool {
	for _, p := range patterns {
		if p == value {
			return true
		}
		if strings.HasSuffix(p, ".*") && strings.HasPrefix(value, strings.TrimSuffix(p, "*")) {
			return true
		}
	}
	return false
}
func PublicEntry(e map[string]any, all bool) map[string]any {
	out := make(map[string]any, len(e))
	for k, v := range e {
		out[k] = v
	}
	evt := fmt.Sprint(out["evt"])
	if !all && (evt == "proc.panic" || evt == "http.panic") {
		delete(out, "stack")
	}
	return out
}
func Compact(e map[string]any) string {
	tr, _ := e["trace"].(map[string]any)
	id := fmt.Sprint(tr["turn"])
	if id == "" || id == "<nil>" {
		id = fmt.Sprint(e["boot"])
	}
	return fmt.Sprintf("%s %s %-28s %s %s", e["ts"], strings.ToUpper(fmt.Sprint(e["lvl"])), evtOf(e), id, e["msg"])
}
func evtOf(e map[string]any) string { return fmt.Sprint(e["evt"]) }

type FollowState struct {
	Offsets map[string]int64
	Inodes  map[string]os.FileInfo
	Seen    map[string]bool
}

func NewFollowState() *FollowState {
	return &FollowState{Offsets: map[string]int64{}, Inodes: map[string]os.FileInfo{}, Seen: map[string]bool{}}
}
func (s *FollowState) Poll(paths []string, filter Filter, emit func(map[string]any)) error {
	for _, path := range paths {
		info, err := os.Stat(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		old := s.Inodes[path]
		if old != nil && !os.SameFile(old, info) {
			s.Offsets[path] = 0
			s.Seen = map[string]bool{}
		}
		s.Inodes[path] = info
		offset := s.Offsets[path]
		if offset > info.Size() {
			offset = 0
		}
		f, err := os.Open(path)
		if err != nil {
			continue
		}
		if _, err = f.Seek(offset, io.SeekStart); err != nil {
			f.Close()
			continue
		}
		data, readErr := io.ReadAll(f)
		f.Close()
		if readErr != nil {
			continue
		}
		lastNewline := -1
		for i, b := range data {
			if b == '\n' {
				lastNewline = i
			}
		}
		if lastNewline < 0 {
			continue
		}
		for _, line := range strings.Split(string(data[:lastNewline]), "\n") {
			entry, _, ok := parseEntry([]byte(line), path)
			if !ok || !filter.Match(entry) {
				continue
			}
			key := fmt.Sprintf("%s/%v/%v", path, entry["boot"], entry["seq"])
			if key != "" && s.Seen[key] {
				continue
			}
			s.Seen[key] = true
			emit(entry)
		}
		s.Offsets[path] = offset + int64(lastNewline+1)
	}
	return nil
}

var ErrNoEntries = errors.New("no matching log entries")

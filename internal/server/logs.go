package server

import (
	"bytes"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/tigerAgent/tigerAgent/internal/config"
	"github.com/tigerAgent/tigerAgent/internal/proto"
)

// Server log management API.
//
// The browser may run on a different host than the server (remote
// deployment over HTTP), so "open the log file" is not an option for it:
// the server has to stream the content, and clearing logs has to go through
// the API as well. Every endpoint is restricted to the server's own log
// files (tigerAgent.log / panic dumps / rotated backups) — arbitrary path
// access would turn the API into a filesystem browser.
const (
	// defaultLogTailLines matches `tigerAgent logs` so the API view and the
	// CLI show the same window.
	defaultLogTailLines = 1000
	// maxLogTailLines bounds a single text response by line count.
	maxLogTailLines = 20000
	// maxLogViewBytes bounds a non-download response: the regular log can
	// reach 10MB (lumberjack MaxSize) and rendering that in a <pre> freezes
	// the webview. Downloads are not capped.
	maxLogViewBytes = 4 << 20
)

// logFilesDir is the directory holding the server's log files.
func logFilesDir() string {
	return filepath.Dir(config.GlobalLogPath())
}

// isSafeLogName reports whether name may be served. Only the log files
// tigerAgent itself writes are allowed, and only as bare file names: any
// separator or ".." would escape logFilesDir.
func isSafeLogName(name string) bool {
	if name == "" || name != filepath.Base(name) {
		return false
	}
	if strings.ContainsAny(name, `/\:`) || strings.Contains(name, "..") {
		return false
	}
	// tigerAgent.jsonl (active JSONL log), tigerAgent.log,
	// tigerAgent-panic.log, tigerAgent-panic.log.prev
	return strings.HasPrefix(name, "tigerAgent") &&
		(strings.HasSuffix(name, ".jsonl") || strings.HasSuffix(name, ".log") || strings.HasSuffix(name, ".log.prev"))
}

// resolveLogPath validates name and returns its absolute path.
func resolveLogPath(name string) (string, error) {
	if !isSafeLogName(name) {
		return "", fmt.Errorf("invalid log file name: %s", name)
	}
	return filepath.Join(logFilesDir(), name), nil
}

// listLogFiles returns the allowed log files present in dir, newest content
// first for the regular log (clients default to files[0]).
func listLogFiles(dir string) ([]proto.LogFileInfo, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	files := make([]proto.LogFileInfo, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if !isSafeLogName(name) {
			continue
		}
		info, statErr := entry.Info()
		if statErr != nil || info.IsDir() {
			continue
		}
		files = append(files, proto.LogFileInfo{
			Name:     name,
			Size:     info.Size(),
			Modified: info.ModTime().Format(time.RFC3339),
		})
	}
	// tigerAgent.log is the interesting one for 99% of triage: keep it first,
	// then the panic dumps, then everything else alphabetically.
	sort.SliceStable(files, func(i, j int) bool {
		pi, pj := logFileRank(files[i].Name), logFileRank(files[j].Name)
		if pi != pj {
			return pi < pj
		}
		return files[i].Name < files[j].Name
	})
	return files, nil
}

func logFileRank(name string) int {
	switch name {
	case filepath.Base(config.GlobalLogPath()):
		return 0
	case "tigerAgent-panic.log":
		return 1
	default:
		return 2
	}
}

// tailBytes keeps the last n lines of data. n <= 0 returns data unchanged.
func tailBytes(data []byte, n int) []byte {
	if n <= 0 || len(data) == 0 {
		return data
	}
	trimmed := bytes.TrimRight(data, "\n")
	end := len(trimmed)
	for i := 0; i < n; i++ {
		j := bytes.LastIndexByte(trimmed[:end], '\n')
		if j < 0 {
			// Fewer lines than requested: keep the original bytes (including
			// the trailing newline) so the output is byte-identical to the log.
			return data
		}
		end = j
	}
	return trimmed[end+1:]
}

// readLogContent reads path and applies the tail / size limits.
// whole=true (download) skips the byte cap but still honours tail when > 0.
func readLogContent(path string, tail int, whole bool) ([]byte, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	data = tailBytes(data, tail)
	if !whole && len(data) > maxLogViewBytes {
		data = data[len(data)-maxLogViewBytes:]
		// Drop the partial first line so the view starts on a record boundary.
		if i := bytes.IndexByte(data, '\n'); i >= 0 && i+1 < len(data) {
			data = data[i+1:]
		}
	}
	return data, nil
}

// handleGetLogs lists the server log files.
//
//	@Summary		List server log files
//	@Tags			system
//	@Produce		json
//	@Success		200	{object}	proto.LogFileList
//	@Failure		500	{object}	proto.Error
//	@Router			/logs [get]
func (c *controllerV1) handleGetLogs(w http.ResponseWriter, _ *http.Request) {
	dir := logFilesDir()
	files, err := listLogFiles(dir)
	if err != nil {
		jsonError(w, http.StatusInternalServerError, err.Error())
		return
	}
	jsonEncode(w, proto.LogFileList{Dir: dir, Files: files})
}

// handleGetLogFile streams one log file as text/plain.
//
//	@Summary		Read a server log file
//	@Description	Tail (default 1000 lines, `tail=0` = whole file) or download one of the server's log files.
//	@Tags			system
//	@Produce		plain
//	@Param			name		path	string	true	"Log file name (from GET /logs)"
//	@Param			tail		query	int		false	"Lines to return; 0 = whole file"
//	@Param			download	query	bool	false	"Send as attachment (Content-Disposition)"
//	@Success		200	{string}	string
//	@Failure		400	{object}	proto.Error
//	@Failure		404	{object}	proto.Error
//	@Failure		500	{object}	proto.Error
//	@Router			/logs/{name} [get]
func (c *controllerV1) handleGetLogFile(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	path, err := resolveLogPath(name)
	if err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}

	query := r.URL.Query()
	download := query.Get("download") == "1" || query.Get("download") == "true"

	// Downloading without an explicit tail means "the whole file": a
	// truncated attachment is worse than useless when reporting a bug.
	tail := defaultLogTailLines
	if download {
		tail = 0
	}
	if raw := strings.TrimSpace(query.Get("tail")); raw != "" {
		n, parseErr := strconv.Atoi(raw)
		if parseErr != nil || n < 0 {
			jsonError(w, http.StatusBadRequest, "invalid tail: must be a non-negative integer")
			return
		}
		tail = min(n, maxLogTailLines)
	}

	data, err := readLogContent(path, tail, download)
	if err != nil {
		if os.IsNotExist(err) {
			jsonError(w, http.StatusNotFound, "log file not found: "+name)
			return
		}
		jsonError(w, http.StatusInternalServerError, err.Error())
		return
	}

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if download {
		w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

// clearLogFiles empties every log file the API exposes. The active log is
// truncated instead of removed: the process's rotating writer keeps it open
// for its whole lifetime, so deleting it fails on Windows and would leave
// the writer on an orphaned inode on Unix. Everything else (panic dumps,
// .prev, rotated backups) is unlinked; panic writes recreate their file on
// demand, so the server keeps logging without a restart.
func clearLogFiles(dir string) (proto.LogClearResult, error) {
	result := proto.LogClearResult{Dir: dir, Truncated: []string{}, Removed: []string{}}
	// The writer may still be on the legacy .log name (old binary / upgrade in
	// progress). On Unix, unlinking an open log file makes subsequent writes go
	// to the deleted inode, so the UI would stay empty forever. Truncate every
	// candidate active name in place instead of removing it.
	active := map[string]bool{
		filepath.Base(config.GlobalLogPath()): true,
		"tigerAgent.log":                      true,
		"tigerAgent.jsonl":                    true,
	}
	files, err := listLogFiles(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return result, nil
		}
		return result, err
	}
	for _, f := range files {
		path := filepath.Join(dir, f.Name)
		if active[f.Name] {
			if truncateErr := os.Truncate(path, 0); truncateErr != nil {
				return result, fmt.Errorf("truncate %s: %w", f.Name, truncateErr)
			}
			result.Truncated = append(result.Truncated, f.Name)
			continue
		}
		if removeErr := os.Remove(path); removeErr != nil && !os.IsNotExist(removeErr) {
			return result, fmt.Errorf("remove %s: %w", f.Name, removeErr)
		}
		result.Removed = append(result.Removed, f.Name)
	}
	return result, nil
}

// handleDeleteLogs clears the server's log files.
//
//	@Summary		Clear server log files
//	@Description	Truncates the active log in place and deletes panic dumps / rotated backups; logging continues without a restart.
//	@Tags			system
//	@Produce		json
//	@Success		200	{object}	proto.LogClearResult
//	@Failure		500	{object}	proto.Error
//	@Router			/logs [delete]
func (c *controllerV1) handleDeleteLogs(w http.ResponseWriter, _ *http.Request) {
	result, err := clearLogFiles(logFilesDir())
	if err != nil {
		jsonError(w, http.StatusInternalServerError, err.Error())
		return
	}
	jsonEncode(w, result)
}

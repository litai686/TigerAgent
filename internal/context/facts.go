package context

import (
	"encoding/json"
	"regexp"
	"strings"
	"sync"

	"github.com/tigerAgent/tigerAgent/internal/message"
)

// Session facts are DETERMINISTIC statements about what the session did —
// files written, commits made, archived entry refs — extracted from the
// message stream by code, never written by the model. They are pinned onto the
// summary next to the Rail 0 anchor block and, exactly like anchors, parsed
// back from the previous summary and stripped before the text is archived, so
// the block accumulates across compactions instead of duplicating or being fed
// to the LLM again.
//
// The point is to remove the two failures abstractive summaries are worst at:
// a path or commit hash that comes back paraphrased/wrong, and the model not
// knowing that older history is addressable by #N.
const (
	factHeader    = "[Session Facts]"
	factModified  = "Modified"
	factCreated   = "Created"
	factRead      = "Read"
	factCommits   = "Commits"
	factArchived  = "Archived"
	factsCategory = 10 // files listed per category before "(+N more)"
	factsCommits  = 8  // commits listed before dropping the oldest
	// factsBlockMaxChars bounds the rendered block. The block is small on
	// purpose: it must never compete with the summary's own prose for budget.
	factsBlockMaxChars = 600
)

// Tool names whose call means "this file was modified". Matched
// case-insensitively; tigerAgent's editing tools all take a "file_path" arg.
var factModifyTools = map[string]bool{
	"edit":      true,
	"multiedit": true,
}

// Tool names whose call means "this file was written" (created or overwritten).
var factWriteTools = map[string]bool{
	"write": true,
}

var (
	reGitCommit  = regexp.MustCompile(`\bgit\s+commit\b`)
	reCommitMsg  = regexp.MustCompile(`-m\s+(?:"((?:[^"\\]|\\.)*)"|'((?:[^'\\]|\\.)*)'|(\S+))`)
	reCommitHash = regexp.MustCompile(`\[[\w./-]+\s+([0-9a-f]{7,12})\]`)
	reAnyHash    = regexp.MustCompile(`\b([0-9a-f]{7,12})\b`)
	reArchiveRef = regexp.MustCompile(`#(\d+)\.\.#(\d+)`)
)

type FactLedger struct {
	mu          sync.Mutex
	modified    []string
	created     []string
	read        []string
	commits     []string
	archivedMin int
	archivedMax int
}

func NewFactLedger() *FactLedger {
	return &FactLedger{archivedMin: -1, archivedMax: -1}
}

func (l *FactLedger) Len() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.modified) + len(l.created) + len(l.read) + len(l.commits)
}

func (l *FactLedger) MergeFromMessages(msgs []message.Message, reads []string) {
	l.mu.Lock()
	defer l.mu.Unlock()

	pendingCommit := map[string]int{}
	commits := make([]string, 0, 4)

	for _, m := range msgs {
		for _, part := range m.Parts {
			switch p := part.(type) {
			case message.ToolCall:
				name := strings.ToLower(strings.TrimSpace(p.Name))
				args := decodeToolInput(p.Input)
				if path := args["file_path"]; path != "" {
					switch {
					case factWriteTools[name]:
						l.addUnique(&l.created, path)
					case factModifyTools[name]:
						l.addUnique(&l.modified, path)
					}
				}
				if name == "bash" {
					if subject := commitSubject(args["command"]); subject != "" {
						commits = append(commits, subject)
						if p.ID != "" {
							pendingCommit[p.ID] = len(commits) - 1
						}
					}
				}
			case message.ToolResult:
				if p.IsError {
					continue
				}
				idx, ok := pendingCommit[p.ToolCallID]
				if !ok {
					continue
				}
				if h := commitHash(p.Content); h != "" {
					commits[idx] = h + ": " + commits[idx]
					delete(pendingCommit, p.ToolCallID)
				}
			}
		}
	}

	for _, c := range commits {
		l.addUnique(&l.commits, c)
	}
	for _, p := range reads {
		l.addUnique(&l.read, p)
	}
	l.dropWhere(&l.created, func(p string) bool { return contains(l.modified, p) })
}

func (l *FactLedger) MergeReadFiles(paths []string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, p := range paths {
		l.addUnique(&l.read, p)
	}
}

func (l *FactLedger) MergeFromText(text string) {
	idx := strings.Index(text, factHeader)
	if idx < 0 {
		return
	}
	body := text[idx+len(factHeader):]
	if sep := strings.Index(body, "\n---\n"); sep >= 0 {
		body = body[:sep]
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, raw := range strings.Split(body, "\n") {
		line := strings.TrimSpace(raw)
		label, items, ok := splitFactLine(line)
		if !ok {
			continue
		}
		switch label {
		case factModified:
			for _, it := range items {
				l.addUnique(&l.modified, it)
			}
		case factCreated:
			for _, it := range items {
				l.addUnique(&l.created, it)
			}
		case factRead:
			for _, it := range items {
				l.addUnique(&l.read, it)
			}
		case factCommits:
			for _, it := range items {
				l.addUnique(&l.commits, it)
			}
		case factArchived:
			if m := reArchiveRef.FindStringSubmatch(line); m != nil {
				l.noteArchivedLocked(atoiSafe(m[1]), atoiSafe(m[2]))
			}
		}
	}
}

func (l *FactLedger) NoteArchived(minIdx, maxIdx int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.noteArchivedLocked(minIdx, maxIdx)
}

func (l *FactLedger) noteArchivedLocked(minIdx, maxIdx int) {
	if minIdx > maxIdx {
		minIdx, maxIdx = maxIdx, minIdx
	}
	if minIdx < 0 {
		return
	}
	if l.archivedMin < 0 || minIdx < l.archivedMin {
		l.archivedMin = minIdx
	}
	if maxIdx > l.archivedMax {
		l.archivedMax = maxIdx
	}
}

func (l *FactLedger) Render() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.modified) == 0 && len(l.created) == 0 && len(l.read) == 0 &&
		len(l.commits) == 0 && l.archivedMax < 0 {
		return ""
	}

	modified := shortenAll(l.modified)
	created := shortenAll(dropAll(l.created, l.modified))
	read := shortenAll(dropAll(l.read, append(append([]string{}, l.modified...), l.created...)))
	created = dropAll(created, modified)

	plans := []struct {
		read, created  bool
		commits, files int
	}{
		{true, true, factsCommits, factsCategory},
		{false, true, factsCommits, factsCategory},
		{false, true, 3, factsCategory},
		{false, false, 3, factsCategory},
		{false, false, 3, 5},
		{false, false, 0, 5},
	}
	for _, plan := range plans {
		block := l.renderLocked(modified, created, read, plan.read, plan.created, plan.commits, plan.files)
		if block == "" || len(block) <= factsBlockMaxChars {
			return block
		}
	}
	return l.renderLocked(modified, created, read, false, false, 0, 3)
}

func (l *FactLedger) renderLocked(modified, created, read []string, withRead, withCreated bool, commitLimit, fileLimit int) string {
	var lines []string
	if s := factLine(factModified, modified, fileLimit); s != "" {
		lines = append(lines, s)
	}
	if withCreated {
		if s := factLine(factCreated, created, fileLimit); s != "" {
			lines = append(lines, s)
		}
	}
	if withRead {
		if s := factLine(factRead, read, fileLimit); s != "" {
			lines = append(lines, s)
		}
	}
	if commitLimit > 0 && len(l.commits) > 0 {
		commits := l.commits
		if len(commits) > commitLimit {
			commits = commits[len(commits)-commitLimit:]
		}
		lines = append(lines, "- "+factCommits+": "+strings.Join(commits, " | "))
	}
	if l.archivedMax >= 0 {
		lines = append(lines, "- "+factArchived+": entries #"+itoa(l.archivedMin)+"..#"+itoa(l.archivedMax)+
			" (searchable with the recall tool: range:["+itoa(l.archivedMin)+","+itoa(l.archivedMax)+"], expand:[N])")
	}
	if len(lines) == 0 {
		return ""
	}
	return factHeader + "\n" + strings.Join(lines, "\n")
}

func StripFactBlock(text string) string {
	idx := strings.Index(text, factHeader)
	if idx < 0 {
		return text
	}
	head := strings.TrimSuffix(text[:idx], "---\n")
	rest := text[idx:]
	if end := strings.Index(rest, "\n---\n"); end >= 0 {
		rest = rest[end+len("\n---\n"):]
	} else {
		rest = ""
	}
	return head + rest
}

func decodeToolInput(raw string) map[string]string {
	out := map[string]string{}
	if raw == "" {
		return out
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return out
	}
	for _, k := range []string{"file_path", "command"} {
		if v, ok := m[k].(string); ok {
			out[k] = v
		}
	}
	return out
}

func commitSubject(cmd string) string {
	if cmd == "" || !reGitCommit.MatchString(cmd) {
		return ""
	}
	m := reCommitMsg.FindStringSubmatch(cmd)
	if m == nil {
		return ""
	}
	msg := m[1]
	if msg == "" {
		msg = m[2]
	}
	if msg == "" {
		msg = m[3]
	}
	if strings.HasPrefix(msg, "$(cat") || strings.HasPrefix(msg, "$( <") {
		if body := heredocFirstLine(cmd); body != "" {
			msg = body
		}
	}
	msg = strings.ReplaceAll(msg, `\"`, `"`)
	msg = strings.ReplaceAll(msg, `\'`, `'`)
	if i := strings.IndexAny(msg, "\r\n"); i >= 0 {
		msg = msg[:i]
	}
	msg = strings.TrimSpace(msg)
	if msg == "" || strings.HasPrefix(msg, "$(") {
		return ""
	}
	return clipRunes(msg, 80)
}

var heredocDelimiterRE = regexp.MustCompile(`<<-?\s*["']?([A-Za-z_]\w*)["']?`)

func heredocFirstLine(cmd string) string {
	lines := strings.Split(cmd, "\n")
	for i, line := range lines {
		if !strings.Contains(line, "<<") {
			continue
		}
		delim := ""
		if m := heredocDelimiterRE.FindStringSubmatch(line); m != nil {
			delim = m[1]
		}
		for j := i + 1; j < len(lines); j++ {
			t := strings.TrimSpace(lines[j])
			if t == "" {
				continue
			}
			if delim != "" && t == delim {
				break
			}
			if strings.Trim(t, `)"'`) == "" {
				break
			}
			return t
		}
	}
	return ""
}

func commitHash(output string) string {
	if m := reCommitHash.FindStringSubmatch(output); m != nil {
		return m[1]
	}
	first := output
	if i := strings.IndexAny(output, "\r\n"); i >= 0 {
		first = output[:i]
	}
	if m := reAnyHash.FindStringSubmatch(first); m != nil {
		return m[1]
	}
	return ""
}

func factLine(label string, items []string, limit int) string {
	if len(items) == 0 {
		return ""
	}
	total := len(items)
	if limit > 0 && total > limit {
		items = items[:limit]
	}
	line := "- " + label + ": " + strings.Join(items, ", ")
	if total > len(items) {
		line += " (+" + itoa(total-len(items)) + " more)"
	}
	return line
}

func splitFactLine(line string) (string, []string, bool) {
	if !strings.HasPrefix(line, "- ") {
		return "", nil, false
	}
	body := strings.TrimPrefix(line, "- ")
	colon := strings.Index(body, ": ")
	if colon < 0 {
		return "", nil, false
	}
	label := body[:colon]
	rest := stripCapMarker(body[colon+2:])
	if rest == "" {
		return "", nil, false
	}
	sep := ", "
	if label == factCommits {
		sep = " | "
	}
	var items []string
	for _, it := range strings.Split(rest, sep) {
		it = strings.TrimSpace(it)
		if it != "" {
			items = append(items, it)
		}
	}
	return label, items, len(items) > 0
}

func stripCapMarker(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndex(s, " (+"); i >= 0 && strings.HasSuffix(s, " more)") {
		return strings.TrimSpace(s[:i])
	}
	return s
}

func (l *FactLedger) addUnique(dst *[]string, item string) {
	item = strings.TrimSpace(item)
	if item == "" {
		return
	}
	if contains(*dst, item) {
		return
	}
	*dst = append(*dst, item)
}

func (l *FactLedger) dropWhere(dst *[]string, pred func(string) bool) {
	kept := (*dst)[:0]
	for _, it := range *dst {
		if !pred(it) {
			kept = append(kept, it)
		}
	}
	*dst = kept
}

func dropAll(items, remove []string) []string {
	out := make([]string, 0, len(items))
	for _, it := range items {
		if !contains(remove, it) {
			out = append(out, it)
		}
	}
	return out
}

func contains(list []string, item string) bool {
	for _, it := range list {
		if it == item {
			return true
		}
	}
	return false
}

func shortenAll(paths []string) []string {
	if len(paths) == 0 {
		return nil
	}
	norm := make([]string, len(paths))
	for i, p := range paths {
		norm[i] = strings.ReplaceAll(p, "\\", "/")
	}
	prefix := commonDirPrefix(norm)
	out := make([]string, len(norm))
	for i, p := range norm {
		if prefix != "" && strings.HasPrefix(p, prefix) {
			out[i] = p[len(prefix):]
		} else {
			out[i] = p
		}
	}
	return out
}

func commonDirPrefix(paths []string) string {
	var abs []string
	for _, p := range paths {
		if strings.HasPrefix(p, "/") || isWindowsAbs(p) {
			abs = append(abs, p)
		}
	}
	if len(abs) < 2 {
		return ""
	}
	split := make([][]string, len(abs))
	minLen := 1 << 30
	for i, p := range abs {
		split[i] = strings.Split(p, "/")
		if n := len(split[i]); n < minLen {
			minLen = n
		}
	}
	i := 0
	for i < minLen-1 {
		seg := split[0][i]
		same := true
		for _, s := range split[1:] {
			if s[i] != seg {
				same = false
				break
			}
		}
		if !same {
			break
		}
		i++
	}
	if i < 2 {
		return ""
	}
	return strings.Join(split[0][:i], "/") + "/"
}

func isWindowsAbs(p string) bool {
	if len(p) < 3 {
		return false
	}
	c := p[0]
	return ((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')) && p[1] == ':' && p[2] == '/'
}

func clipRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}

func atoiSafe(s string) int {
	n := 0
	for _, r := range s {
		if r < '0' || r > '9' {
			return -1
		}
		n = n*10 + int(r-'0')
	}
	return n
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

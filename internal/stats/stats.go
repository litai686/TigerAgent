package stats

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/tigerAgent/tigerAgent/internal/config"
	"github.com/tigerAgent/tigerAgent/internal/db"
	"github.com/tigerAgent/tigerAgent/internal/projects"
)

const (
	StatusOK      = "ok"
	StatusEmpty   = "empty"
	StatusNoData  = "no_data"
	StatusMissing = "missing"
	StatusError   = "error"
)

const (
	cacheStructureVersion = 2
	toolTopN              = 8
	dailyWindowDays       = 30
	recentMessageWindow   = 5
	dirtySelectiveLimit   = 512
	maxScanWorkers        = 4
)

type TokenBuckets struct {
	Total         int64 `json:"total"`
	UserText      int64 `json:"user_text"`
	AssistantText int64 `json:"assistant_text"`
	Reasoning     int64 `json:"reasoning"`
	ToolInput     int64 `json:"tool_input"`
	ToolResult    int64 `json:"tool_result"`
}

type ToolCount struct {
	Name  string `json:"name"`
	Count int64  `json:"count"`
}

type DailyPoint struct {
	Day       string `json:"day"`
	Rounds    int64  `json:"rounds"`
	Steps     int64  `json:"steps"`
	ToolCalls int64  `json:"tool_calls"`
	Tokens    int64  `json:"tokens"`
}

type StatsTotal struct {
	Projects            int          `json:"projects"`
	ProjectsWithData    int          `json:"projects_with_data"`
	ProjectsEmpty       int          `json:"projects_empty"`
	ProjectsUnavailable int          `json:"projects_unavailable"`
	Sessions            int64        `json:"sessions"`
	TopSessions         int64        `json:"top_sessions"`
	Rounds              int64        `json:"rounds"`
	Steps               int64        `json:"steps"`
	ToolCalls           int64        `json:"tool_calls"`
	ActiveSeconds       int64        `json:"active_seconds"`
	AvgRoundSeconds     int64        `json:"avg_round_seconds"`
	FirstActiveAt       int64        `json:"first_active_at"`
	LastActiveAt        int64        `json:"last_active_at"`
	Tokens              TokenBuckets `json:"tokens"`
}

type ProjectStats struct {
	Path            string       `json:"path"`
	Paths           []string     `json:"paths"`
	Name            string       `json:"name"`
	IsDefault       bool         `json:"is_default"`
	DataDir         string       `json:"data_dir"`
	Status          string       `json:"status"`
	Error           string       `json:"error"`
	Sessions        int64        `json:"sessions"`
	TopSessions     int64        `json:"top_sessions"`
	Rounds          int64        `json:"rounds"`
	Steps           int64        `json:"steps"`
	ToolCalls       int64        `json:"tool_calls"`
	ActiveSeconds   int64        `json:"active_seconds"`
	AvgRoundSeconds int64        `json:"avg_round_seconds"`
	FirstActiveAt   int64        `json:"first_active_at"`
	LastActiveAt    int64        `json:"last_active_at"`
	Tokens          TokenBuckets `json:"tokens"`
	Tools           []ToolCount  `json:"tools"`
}

type StatsOverview struct {
	GeneratedAt int64          `json:"generated_at"`
	Total       StatsTotal     `json:"total"`
	Projects    []ProjectStats `json:"projects"`
	ToolUsage   []ToolCount    `json:"tool_usage"`
	Daily       []DailyPoint   `json:"daily"`
}

type Options struct {
	Force bool
	Now   time.Time
}

type Service struct {
	mu    sync.Mutex
	cache map[string]cacheEntry
	locks map[string]*sync.Mutex
}

func NewService() *Service {
	return &Service{cache: make(map[string]cacheEntry), locks: make(map[string]*sync.Mutex)}
}

type fileStamp struct {
	version  int
	mainSize int64
	mainMod  int64
	walSize  int64
	walMod   int64
}

type dayAccum struct {
	rounds    int64
	steps     int64
	toolCalls int64
	tokens    int64
}

type scanResult struct {
	sessions      int64
	topSessions   int64
	rounds        int64
	steps         int64
	toolCalls     int64
	activeSeconds int64
	firstActiveAt int64
	lastActiveAt  int64
	tokens        TokenBuckets
	tools         []ToolCount
	daily         map[string]dayAccum
}

type msgState struct {
	role      string
	updatedAt int64
	tokens    TokenBuckets
	toolCalls int64
	tools     []ToolCount
}

type cacheEntry struct {
	stamp     fileStamp
	result    scanResult
	msgs      map[string]*msgState
	scannedAt int64
	gen       uint64
}

type workdirGroup struct {
	key        string
	dataDir    string
	paths      []string
	path       string
	isDefault  bool
	standalone bool
	status     string
}

type groupResult struct {
	ps  ProjectStats
	res scanResult
}

func (s *Service) Overview(ctx context.Context, workdirs []config.DesktopWorkdir, opts Options) (StatsOverview, error) {
	if err := ctx.Err(); err != nil {
		return StatsOverview{}, err
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}
	registry := loadRegistry()
	groups := buildGroups(workdirs, registry)

	results := make([]groupResult, len(groups))
	workers := len(groups)
	if n := runtime.NumCPU(); workers > n {
		workers = n
	}
	if workers > maxScanWorkers {
		workers = maxScanWorkers
	}
	if workers < 1 {
		workers = 1
	}
	sem := make(chan struct{}, workers)
	var wg sync.WaitGroup
	for i, g := range groups {
		wg.Add(1)
		go func(i int, g *workdirGroup) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			if ctx.Err() != nil {
				return
			}
			results[i] = s.scanGroup(ctx, g, opts.Force)
		}(i, g)
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return StatsOverview{}, err
	}

	out := StatsOverview{
		GeneratedAt: now.Unix(),
		Projects:    make([]ProjectStats, 0, len(groups)),
		ToolUsage:   []ToolCount{},
	}
	total := StatsTotal{Projects: len(groups)}
	mergedDaily := make(map[string]dayAccum)
	toolTotals := make(map[string]int64)

	for i := range results {
		ps := results[i].ps
		res := results[i].res
		switch ps.Status {
		case StatusOK:
			total.ProjectsWithData++
			total.Sessions += ps.Sessions
			total.TopSessions += ps.TopSessions
			total.Rounds += ps.Rounds
			total.Steps += ps.Steps
			total.ToolCalls += ps.ToolCalls
			total.ActiveSeconds += ps.ActiveSeconds
			if ps.FirstActiveAt > 0 && (total.FirstActiveAt == 0 || ps.FirstActiveAt < total.FirstActiveAt) {
				total.FirstActiveAt = ps.FirstActiveAt
			}
			if ps.LastActiveAt > total.LastActiveAt {
				total.LastActiveAt = ps.LastActiveAt
			}
			addTokens(&total.Tokens, ps.Tokens)
			for _, tc := range res.tools {
				toolTotals[tc.Name] += tc.Count
			}
			for day, acc := range res.daily {
				cur := mergedDaily[day]
				cur.rounds += acc.rounds
				cur.steps += acc.steps
				cur.toolCalls += acc.toolCalls
				cur.tokens += acc.tokens
				mergedDaily[day] = cur
			}
		case StatusEmpty:
			total.ProjectsEmpty++
		default:
			total.ProjectsUnavailable++
		}
		out.Projects = append(out.Projects, ps)
	}

	total.AvgRoundSeconds = avgRoundSeconds(total.ActiveSeconds, total.Rounds)
	finalizeTokens(&total.Tokens)
	out.Total = total
	out.ToolUsage = topTools(toolTotals, toolTopN)
	out.Daily = buildDaily(mergedDaily, now)
	return out, nil
}

func (s *Service) scanGroup(ctx context.Context, g *workdirGroup, force bool) groupResult {
	ps := ProjectStats{
		Path:      g.path,
		Paths:     append([]string(nil), g.paths...),
		Name:      projectName(g.path),
		IsDefault: g.isDefault,
		DataDir:   g.dataDir,
		Tools:     []ToolCount{},
	}
	res := scanResult{}
	if g.standalone {
		ps.Status = g.status
		return groupResult{ps: ps, res: res}
	}
	ps.Status = StatusError
	dbPath := filepath.Join(g.dataDir, "tigerAgent.db")
	stamp, err := fileStampOf(dbPath)
	if err != nil {
		ps.Error = err.Error()
		return groupResult{ps: ps, res: res}
	}
	scanned, scanErr := s.getOrScan(ctx, g.key, dbPath, stamp, force)
	if scanErr != nil {
		ps.Error = scanErr.Error()
		return groupResult{ps: ps, res: res}
	}
	res = scanned
	if res.sessions == 0 {
		ps.Status = StatusEmpty
	} else {
		ps.Status = StatusOK
	}
	ps.Sessions = res.sessions
	ps.TopSessions = res.topSessions
	ps.Rounds = res.rounds
	ps.Steps = res.steps
	ps.ToolCalls = res.toolCalls
	ps.ActiveSeconds = res.activeSeconds
	ps.AvgRoundSeconds = avgRoundSeconds(res.activeSeconds, res.rounds)
	ps.FirstActiveAt = res.firstActiveAt
	ps.LastActiveAt = res.lastActiveAt
	ps.Tokens = res.tokens
	ps.Tools = topToolsFromSorted(res.tools, toolTopN)
	return groupResult{ps: ps, res: res}
}

func finalizeTokens(t *TokenBuckets) {
	t.Total = t.UserText + t.AssistantText + t.Reasoning + t.ToolInput + t.ToolResult
}

func addTokens(dst *TokenBuckets, src TokenBuckets) {
	dst.UserText += src.UserText
	dst.AssistantText += src.AssistantText
	dst.Reasoning += src.Reasoning
	dst.ToolInput += src.ToolInput
	dst.ToolResult += src.ToolResult
}

func avgRoundSeconds(activeSeconds, rounds int64) int64 {
	if rounds <= 0 {
		return 0
	}
	return int64(math.Round(float64(activeSeconds) / float64(rounds)))
}

func loadRegistry() []projects.Project {
	list, err := projects.Load()
	if err != nil || list == nil {
		return nil
	}
	return list.Projects
}

func buildGroups(workdirs []config.DesktopWorkdir, registry []projects.Project) []*workdirGroup {
	groups := make([]*workdirGroup, 0, len(workdirs))
	byKey := make(map[string]*workdirGroup)
	for _, wd := range workdirs {
		workdir := wd.Path
		dataDir, status := resolveWorkdir(workdir, registry)
		if dataDir == "" {
			groups = append(groups, &workdirGroup{
				paths:      []string{workdir},
				path:       workdir,
				isDefault:  wd.IsDefault,
				standalone: true,
				status:     status,
			})
			continue
		}
		key := normalizeDir(dataDir)
		if g, ok := byKey[key]; ok {
			g.paths = append(g.paths, workdir)
			if wd.IsDefault && !g.isDefault {
				g.isDefault = true
				g.path = workdir
			}
			continue
		}
		g := &workdirGroup{
			key:       key,
			dataDir:   filepath.Clean(dataDir),
			paths:     []string{workdir},
			path:      workdir,
			isDefault: wd.IsDefault,
		}
		byKey[key] = g
		groups = append(groups, g)
	}
	return groups
}

func resolveWorkdir(workdir string, registry []projects.Project) (string, string) {
	if workdir == "" {
		return "", StatusMissing
	}
	fi, err := os.Stat(workdir)
	if err != nil || !fi.IsDir() {
		return "", StatusMissing
	}
	if !dirReadable(workdir) {
		return "", StatusMissing
	}
	defaultDir := filepath.Join(workdir, ".tigerAgent")
	if fileExists(filepath.Join(defaultDir, "tigerAgent.db")) {
		return defaultDir, ""
	}
	for _, p := range registry {
		if p.Path != workdir || p.DataDir == "" {
			continue
		}
		if fileExists(filepath.Join(p.DataDir, "tigerAgent.db")) {
			return p.DataDir, ""
		}
	}
	if gitRoot, ok := nearestGitRoot(workdir); ok {
		cur := filepath.Clean(workdir)
		for {
			candidate := filepath.Join(cur, ".tigerAgent")
			if fileExists(filepath.Join(candidate, "tigerAgent.db")) {
				return candidate, ""
			}
			if cur == gitRoot {
				break
			}
			parent := filepath.Dir(cur)
			if parent == cur {
				break
			}
			cur = parent
		}
	}
	return "", StatusNoData
}

func nearestGitRoot(dir string) (string, bool) {
	cur := filepath.Clean(dir)
	for {
		if _, err := os.Stat(filepath.Join(cur, ".git")); err == nil {
			return cur, true
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", false
		}
		cur = parent
	}
}

func fileExists(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && !fi.IsDir()
}

func dirReadable(dir string) bool {
	f, err := os.Open(dir)
	if err != nil {
		return false
	}
	defer f.Close()
	_, err = f.Readdirnames(1)
	return err == nil || errors.Is(err, io.EOF)
}

func normalizeDir(p string) string {
	clean := filepath.Clean(p)
	if abs, err := filepath.Abs(clean); err == nil {
		clean = abs
	}
	if real, err := filepath.EvalSymlinks(clean); err == nil {
		clean = filepath.Clean(real)
	}
	if runtime.GOOS == "windows" {
		clean = strings.ToLower(clean)
	}
	return clean
}

func projectName(path string) string {
	clean := filepath.Clean(path)
	if filepath.Dir(clean) == clean {
		return clean
	}
	return filepath.Base(clean)
}

func fileStampOf(dbPath string) (fileStamp, error) {
	st := fileStamp{version: cacheStructureVersion}
	fi, err := os.Stat(dbPath)
	if err != nil {
		return st, err
	}
	st.mainSize = fi.Size()
	st.mainMod = fi.ModTime().UnixNano()
	if wfi, werr := os.Stat(dbPath + "-wal"); werr == nil {
		st.walSize = wfi.Size()
		st.walMod = wfi.ModTime().UnixNano()
	}
	return st, nil
}

func (s *Service) keyMutex(key string) *sync.Mutex {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.locks[key]
	if m == nil {
		m = &sync.Mutex{}
		s.locks[key] = m
	}
	return m
}

func (s *Service) getOrScan(ctx context.Context, key, dbPath string, stamp fileStamp, force bool) (scanResult, error) {
	s.mu.Lock()
	entry, ok := s.cache[key]
	s.mu.Unlock()
	if ok && !force && entry.stamp == stamp {
		return entry.result, nil
	}
	observedGen := uint64(0)
	if ok {
		observedGen = entry.gen
	}
	keyMu := s.keyMutex(key)
	keyMu.Lock()
	defer keyMu.Unlock()
	s.mu.Lock()
	entry, ok = s.cache[key]
	s.mu.Unlock()
	if ok && entry.stamp == stamp {
		if !force {
			return entry.result, nil
		}
		if entry.gen > observedGen {
			return entry.result, nil
		}
	}
	prevMsgs := entry.msgs
	prevScannedAt := entry.scannedAt
	if !ok {
		prevMsgs = nil
		prevScannedAt = 0
	}
	res, msgs, err := scanDB(ctx, dbPath, prevMsgs, prevScannedAt)
	if err != nil {
		return scanResult{}, err
	}
	nowUnix := time.Now().Unix()
	s.mu.Lock()
	cur, curOK := s.cache[key]
	if force && curOK && cur.stamp == stamp && cur.gen > observedGen {
		s.mu.Unlock()
		return cur.result, nil
	}
	nextGen := uint64(1)
	if curOK && cur.gen >= nextGen {
		nextGen = cur.gen + 1
	}
	if observedGen >= nextGen {
		nextGen = observedGen + 1
	}
	s.cache[key] = cacheEntry{stamp: stamp, result: res, msgs: msgs, scannedAt: nowUnix, gen: nextGen}
	s.mu.Unlock()
	return res, nil
}

func scanDB(ctx context.Context, dbPath string, prevMsgs map[string]*msgState, prevScannedAt int64) (scanResult, map[string]*msgState, error) {
	conn, err := db.OpenReadOnly(dbPath)
	if err != nil {
		return scanResult{}, nil, err
	}
	defer conn.Close()

	tx, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return scanResult{}, nil, err
	}
	defer tx.Rollback()

	res := scanResult{
		tools: []ToolCount{},
		daily: make(map[string]dayAccum),
	}
	topIDs, err := scanSessions(ctx, tx, &res)
	if err != nil {
		return scanResult{}, nil, err
	}
	infos, err := scanMessages(ctx, tx, &res, topIDs)
	if err != nil {
		return scanResult{}, nil, err
	}
	msgs, err := scanMessageParts(ctx, tx, &res, infos, prevMsgs, prevScannedAt)
	if err != nil {
		return scanResult{}, nil, err
	}
	finalizeTokens(&res.tokens)
	return res, msgs, nil
}

func scanSessions(ctx context.Context, tx *sql.Tx, res *scanResult) (map[string]bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, parent_session_id FROM sessions`)
	if err != nil {
		return nil, fmt.Errorf("query sessions: %w", err)
	}
	defer rows.Close()
	top := make(map[string]bool)
	for rows.Next() {
		var id string
		var parent sql.NullString
		if err := rows.Scan(&id, &parent); err != nil {
			return nil, fmt.Errorf("scan sessions: %w", err)
		}
		res.sessions++
		if !parent.Valid {
			res.topSessions++
			top[id] = true
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate sessions: %w", err)
	}
	return top, nil
}

type messageInfo struct {
	rowID     int64
	role      string
	createdAt int64
	updatedAt int64
}

func scanMessages(ctx context.Context, tx *sql.Tx, res *scanResult, topIDs map[string]bool) (map[string]messageInfo, error) {
	rows, err := tx.QueryContext(ctx, `SELECT rowid, id, session_id, role, created_at, updated_at, finished_at
FROM messages
ORDER BY session_id, created_at ASC, rowid ASC`)
	if err != nil {
		return nil, fmt.Errorf("query messages: %w", err)
	}
	defer rows.Close()

	infos := make(map[string]messageInfo)
	var curSession string
	var hasSession bool
	var hasMsg bool
	var startSet bool
	var start int64
	var end int64

	flush := func() {
		if !startSet {
			return
		}
		res.rounds++
		if end > start {
			res.activeSeconds += end - start
		}
		startSet = false
	}

	for rows.Next() {
		var rowID, createdAt, updatedAt int64
		var id, sessionID, role string
		var finishedAt sql.NullInt64
		if err := rows.Scan(&rowID, &id, &sessionID, &role, &createdAt, &updatedAt, &finishedAt); err != nil {
			return nil, fmt.Errorf("scan messages: %w", err)
		}
		infos[id] = messageInfo{rowID: rowID, role: role, createdAt: createdAt, updatedAt: updatedAt}
		finishTs := createdAt
		if finishedAt.Valid && finishedAt.Int64 > createdAt {
			finishTs = finishedAt.Int64
		}
		if !hasMsg || createdAt < res.firstActiveAt {
			res.firstActiveAt = createdAt
		}
		if finishTs > res.lastActiveAt {
			res.lastActiveAt = finishTs
		}
		hasMsg = true

		if role == "assistant" {
			res.steps++
		}
		isTop := topIDs[sessionID]
		day := dayKey(time.Unix(createdAt, 0))
		acc := res.daily[day]
		changed := false
		if role == "assistant" {
			acc.steps++
			changed = true
		}
		if role == "user" && isTop {
			acc.rounds++
			changed = true
		}
		if changed {
			res.daily[day] = acc
		}

		if !hasSession || sessionID != curSession {
			flush()
			curSession = sessionID
			hasSession = true
		}
		if !isTop {
			continue
		}
		if role == "user" {
			if startSet {
				res.rounds++
				if end > start {
					res.activeSeconds += end - start
				}
			}
			startSet = true
			start = createdAt
			end = createdAt
		} else if startSet {
			if finishTs > end {
				end = finishTs
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate messages: %w", err)
	}
	flush()
	return infos, nil
}

type jsonText struct {
	set bool
	val string
}

func (t *jsonText) UnmarshalJSON(b []byte) error {
	trimmed := bytes.TrimSpace(b)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		t.set = false
		t.val = ""
		return nil
	}
	t.set = true
	if trimmed[0] == '"' {
		return json.Unmarshal(trimmed, &t.val)
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, trimmed); err == nil {
		t.val = compact.String()
		return nil
	}
	t.val = string(trimmed)
	return nil
}

type partData struct {
	Text     jsonText `json:"text"`
	Thinking jsonText `json:"thinking"`
	Input    jsonText `json:"input"`
	Content  jsonText `json:"content"`
	Name     jsonText `json:"name"`
}

func (d *partData) UnmarshalJSON(b []byte) error {
	trimmed := bytes.TrimSpace(b)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		*d = partData{}
		return nil
	}
	type plainPartData partData
	var raw plainPartData
	if err := json.Unmarshal(trimmed, &raw); err != nil {
		*d = partData{}
		return nil
	}
	*d = partData(raw)
	return nil
}

type rawPart struct {
	Type jsonText `json:"type"`
	Data partData `json:"data"`
}

func (p *rawPart) UnmarshalJSON(b []byte) error {
	trimmed := bytes.TrimSpace(b)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		*p = rawPart{}
		return nil
	}
	type plainPart rawPart
	var raw plainPart
	if err := json.Unmarshal(trimmed, &raw); err != nil {
		return err
	}
	*p = rawPart(raw)
	return nil
}

func tokenCount(s string) int64 {
	if s == "" {
		return 0
	}
	chars := utf8.RuneCountInString(s)
	totalBytes := len(s)
	wide := (totalBytes - chars) / 2
	return int64(wide) + int64((chars-wide+3)/4)
}

type simplePartData struct {
	Text     string  `json:"text"`
	Thinking string  `json:"thinking"`
	Input    string  `json:"input"`
	Content  string  `json:"content"`
	Name     *string `json:"name"`
}

type simplePart struct {
	Type string         `json:"type"`
	Data simplePartData `json:"data"`
}

func parseMessageParts(role, parts string) *msgState {
	var raw []simplePart
	if err := json.Unmarshal([]byte(parts), &raw); err != nil {
		return parseMessagePartsTolerant(role, parts)
	}
	st := &msgState{role: role}
	var toolCounts map[string]int64
	for i := range raw {
		p := &raw[i]
		switch p.Type {
		case "text":
			n := tokenCount(p.Data.Text)
			if role == "user" {
				st.tokens.UserText += n
			} else if role == "assistant" {
				st.tokens.AssistantText += n
			}
		case "reasoning":
			st.tokens.Reasoning += tokenCount(p.Data.Thinking)
		case "tool_call":
			st.toolCalls++
			st.tokens.ToolInput += tokenCount(p.Data.Input)
			name := "unknown"
			if p.Data.Name != nil {
				name = *p.Data.Name
			}
			if toolCounts == nil {
				toolCounts = make(map[string]int64)
			}
			toolCounts[name]++
		case "tool_result":
			st.tokens.ToolResult += tokenCount(p.Data.Content)
		}
	}
	if len(toolCounts) > 0 {
		st.tools = make([]ToolCount, 0, len(toolCounts))
		for name, count := range toolCounts {
			st.tools = append(st.tools, ToolCount{Name: name, Count: count})
		}
	}
	return st
}

func parseMessagePartsTolerant(role, parts string) *msgState {
	st := &msgState{role: role}
	var raw []rawPart
	if err := json.Unmarshal([]byte(parts), &raw); err != nil {
		return st
	}
	var toolCounts map[string]int64
	for _, p := range raw {
		if !p.Type.set {
			continue
		}
		switch p.Type.val {
		case "text":
			if p.Data.Text.set {
				n := tokenCount(p.Data.Text.val)
				if role == "user" {
					st.tokens.UserText += n
				} else if role == "assistant" {
					st.tokens.AssistantText += n
				}
			}
		case "reasoning":
			if p.Data.Thinking.set {
				st.tokens.Reasoning += tokenCount(p.Data.Thinking.val)
			}
		case "tool_call":
			st.toolCalls++
			if p.Data.Input.set {
				st.tokens.ToolInput += tokenCount(p.Data.Input.val)
			}
			name := "unknown"
			if p.Data.Name.set {
				name = p.Data.Name.val
			}
			if toolCounts == nil {
				toolCounts = make(map[string]int64)
			}
			toolCounts[name]++
		case "tool_result":
			if p.Data.Content.set {
				st.tokens.ToolResult += tokenCount(p.Data.Content.val)
			}
		}
	}
	if len(toolCounts) > 0 {
		st.tools = make([]ToolCount, 0, len(toolCounts))
		for name, count := range toolCounts {
			st.tools = append(st.tools, ToolCount{Name: name, Count: count})
		}
	}
	return st
}

func scanMessageParts(ctx context.Context, tx *sql.Tx, res *scanResult, infos map[string]messageInfo, prevMsgs map[string]*msgState, prevScannedAt int64) (map[string]*msgState, error) {
	msgs := make(map[string]*msgState, len(infos))
	recentCutoff := prevScannedAt - recentMessageWindow
	dirtyRowIDs := make([]int64, 0)
	dirtyIDs := make([]string, 0)
	for id, info := range infos {
		if prev := prevMsgs[id]; prev != nil && prev.role == info.role && prev.updatedAt == info.updatedAt && info.updatedAt < recentCutoff {
			msgs[id] = prev
			continue
		}
		dirtyRowIDs = append(dirtyRowIDs, info.rowID)
		dirtyIDs = append(dirtyIDs, id)
	}
	if len(dirtyRowIDs) > 0 {
		allDirty := len(dirtyRowIDs) == len(infos)
		var dirtySet map[string]struct{}
		var rows *sql.Rows
		var err error
		if allDirty || len(dirtyRowIDs) > dirtySelectiveLimit {
			if !allDirty {
				dirtySet = make(map[string]struct{}, len(dirtyIDs))
				for _, id := range dirtyIDs {
					dirtySet[id] = struct{}{}
				}
			}
			rows, err = tx.QueryContext(ctx, `SELECT id, role, parts FROM messages`)
		} else {
			placeholders := strings.Repeat("?,", len(dirtyRowIDs)-1) + "?"
			args := make([]any, len(dirtyRowIDs))
			for i, rowID := range dirtyRowIDs {
				args[i] = rowID
			}
			rows, err = tx.QueryContext(ctx, `SELECT id, role, parts FROM messages WHERE rowid IN (`+placeholders+`)`, args...)
		}
		if err != nil {
			return nil, fmt.Errorf("query message parts: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var id, role, parts string
			if err := rows.Scan(&id, &role, &parts); err != nil {
				return nil, fmt.Errorf("scan message parts: %w", err)
			}
			info, ok := infos[id]
			if !ok {
				continue
			}
			if dirtySet != nil {
				if _, ok := dirtySet[id]; !ok {
					continue
				}
			}
			st := parseMessageParts(role, parts)
			st.updatedAt = info.updatedAt
			msgs[id] = st
		}
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("iterate message parts: %w", err)
		}
	}
	applyMessageStates(res, infos, msgs)
	return msgs, nil
}

func applyMessageStates(res *scanResult, infos map[string]messageInfo, msgs map[string]*msgState) {
	toolTotals := make(map[string]int64)
	for id, info := range infos {
		st := msgs[id]
		if st == nil {
			continue
		}
		res.toolCalls += st.toolCalls
		addTokens(&res.tokens, st.tokens)
		for _, tc := range st.tools {
			toolTotals[tc.Name] += tc.Count
		}
		day := dayKey(time.Unix(info.createdAt, 0))
		acc := res.daily[day]
		acc.toolCalls += st.toolCalls
		acc.tokens += st.tokens.UserText + st.tokens.AssistantText + st.tokens.Reasoning + st.tokens.ToolInput + st.tokens.ToolResult
		res.daily[day] = acc
	}
	res.tools = sortedTools(toolTotals)
}

func topToolsFromSorted(sorted []ToolCount, limit int) []ToolCount {
	if len(sorted) == 0 {
		return []ToolCount{}
	}
	n := len(sorted)
	if n > limit {
		n = limit
	}
	out := make([]ToolCount, n)
	copy(out, sorted[:n])
	return out
}

func sortedTools(counts map[string]int64) []ToolCount {
	out := make([]ToolCount, 0, len(counts))
	for name, count := range counts {
		out = append(out, ToolCount{Name: name, Count: count})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Name < out[j].Name
	})
	return out
}

func topTools(counts map[string]int64, limit int) []ToolCount {
	out := sortedTools(counts)
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

func dayKey(t time.Time) string {
	return t.In(time.Local).Format("2006-01-02")
}

func buildDaily(days map[string]dayAccum, now time.Time) []DailyPoint {
	localNow := now.In(time.Local)
	today := time.Date(localNow.Year(), localNow.Month(), localNow.Day(), 0, 0, 0, 0, time.Local)
	start := today.AddDate(0, 0, -(dailyWindowDays - 1))
	out := make([]DailyPoint, 0, dailyWindowDays)
	for i := 0; i < dailyWindowDays; i++ {
		d := start.AddDate(0, 0, i)
		key := d.Format("2006-01-02")
		p := DailyPoint{Day: key}
		if acc, ok := days[key]; ok {
			p.Rounds = acc.rounds
			p.Steps = acc.steps
			p.ToolCalls = acc.toolCalls
			p.Tokens = acc.tokens
		}
		out = append(out, p)
	}
	return out
}

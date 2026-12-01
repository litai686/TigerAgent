package log

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"
)

const RecoveryScanBytes = 32 << 20
const HeartbeatLease = 90 * time.Second

type RecoveryReport struct {
	Scanned       int64    `json:"scanned"`
	InferredTurns int      `json:"inferred_turns"`
	InferredTools int      `json:"inferred_tools"`
	PreviousBoots []string `json:"previous_boots"`
}

type recoveredEvent struct {
	Boot           string `json:"boot"`
	PID            int    `json:"pid"`
	TSMS           int64  `json:"ts_ms"`
	Evt            string `json:"evt"`
	Trace          Trace  `json:"trace"`
	TerminalSource string `json:"terminal_source"`
}

func Recover(path string, now time.Time) (RecoveryReport, error) {
	report := RecoveryReport{}
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return report, nil
	}
	if err != nil {
		return report, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return report, err
	}
	start := max(int64(0), info.Size()-RecoveryScanBytes)
	report.Scanned = info.Size() - start
	if _, err = f.Seek(start, io.SeekStart); err != nil {
		return report, err
	}
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	boots := map[string]*bootState{}
	order := []string{}
	turnStarts := map[string]recoveredEvent{}
	turnEnds := map[string]bool{}
	toolStarts := map[string]recoveredEvent{}
	toolEnds := map[string]bool{}
	for scanner.Scan() {
		line := scanner.Bytes()
		if start > 0 && !strings.Contains(string(line), `"boot"`) {
			continue
		}
		var e recoveredEvent
		if json.Unmarshal(line, &e) != nil || e.Boot == "" {
			continue
		}
		bs := boots[e.Boot]
		if bs == nil {
			bs = &bootState{pid: e.PID}
			boots[e.Boot] = bs
			order = append(order, e.Boot)
		}
		if e.TSMS > bs.last {
			bs.last = e.TSMS
		}
		switch e.Evt {
		case "proc.start":
			bs.started = true
		case "proc.exit":
			bs.exited = true
		case "proc.heartbeat":
			bs.heartbeat = e.TSMS
		case "agent.turn.start":
			turnStarts[e.Boot+"/"+e.Trace.Turn] = e
		case "agent.turn.end":
			keyBoot := e.Boot
			if e.Trace.PrevBoot != "" {
				keyBoot = e.Trace.PrevBoot
			}
			turnEnds[keyBoot+"/"+e.Trace.Turn] = true
		case "tool.call.start":
			toolStarts[e.Boot+"/"+e.Trace.ToolCall] = e
		case "tool.call.end":
			keyBoot := e.Boot
			if e.Trace.PrevBoot != "" {
				keyBoot = e.Trace.PrevBoot
			}
			toolEnds[keyBoot+"/"+e.Trace.ToolCall] = true
		}
	}
	if err := scanner.Err(); err != nil {
		return report, err
	}
	w, err := NewWriter(path, "admAgent-server")
	if err != nil {
		return report, err
	}
	defer w.Close()
	for _, boot := range order {
		bs := boots[boot]
		if boot == Boot() || !bs.started || bs.exited {
			continue
		}
		last := bs.heartbeat
		if last == 0 {
			last = bs.last
		}
		if now.Sub(time.UnixMilli(last)) < HeartbeatLease {
			continue
		}
		if processAlive(bs.pid) {
			continue
		}
		report.PreviousBoots = append(report.PreviousBoots, boot)
		for key, e := range turnStarts {
			if !strings.HasPrefix(key, boot+"/") || turnEnds[key] {
				continue
			}
			e.Trace.PrevBoot = boot
			attrs := map[string]any{"outcome": "incomplete", "end_reason": "server_exit", "terminal_source": "inferred", "steps": e.Trace.Step, "dur_ms": 0}
			emitRecovered(w, "agent.turn", "agent.turn.end", "Agent turn inferred after server exit", attrs, e.Trace)
			report.InferredTurns++
		}
		for key, e := range toolStarts {
			if !strings.HasPrefix(key, boot+"/") || toolEnds[key] {
				continue
			}
			e.Trace.PrevBoot = boot
			emitRecovered(w, "tool.call", "tool.call.end", "Tool call inferred after server exit", map[string]any{"terminal_reason": "server_exit", "terminal_source": "inferred", "dur_ms": 0}, e.Trace)
			report.InferredTools++
		}
	}
	return report, w.Flush(context.Background())
}

type bootState struct {
	pid             int
	started, exited bool
	last, heartbeat int64
}

var processAlive = processAliveOS

func emitRecovered(w *Writer, comp, evt, msg string, attrs map[string]any, tr Trace) {
	e := NewEvent(levelInfo(), comp, evt, msg)
	e.Trace = tr
	e.Attrs = attrs
	data, err := e.JSON()
	if err == nil {
		w.Enqueue(data, true)
	}
}

func ParseSince(v string, now time.Time) (time.Time, error) {
	if v == "" {
		return time.Time{}, nil
	}
	if d, err := time.ParseDuration(v); err == nil {
		return now.Add(-d), nil
	}
	t, err := time.Parse(time.RFC3339, v)
	if err != nil {
		return time.Time{}, fmt.Errorf("invalid since %q: %w", v, err)
	}
	return t, nil
}
func ParseUntil(v string, now time.Time) (time.Time, error) {
	if v == "" {
		return time.Time{}, nil
	}
	if d, err := time.ParseDuration(v); err == nil {
		return now.Add(-d), nil
	}
	t, err := time.Parse(time.RFC3339, v)
	if err != nil {
		return time.Time{}, fmt.Errorf("invalid until %q: %w", v, err)
	}
	return t, nil
}
func IsLevelAtLeast(actual, minimum string) bool {
	rank := map[string]int{"debug": 0, "info": 1, "warn": 2, "error": 3}
	return rank[actual] >= rank[minimum]
}
func IntValue(v any) int { return intValue(v) }
func StringValue(v any) string {
	if v == nil {
		return ""
	}
	return fmt.Sprint(v)
}

var ErrPartialLine = errors.New("partial log line")

func ParseTimestamp(v string) int64 { n, _ := strconv.ParseInt(v, 10, 64); return n }

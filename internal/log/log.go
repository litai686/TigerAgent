package log

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tigerAgent/tigerAgent/internal/config"
	"github.com/tigerAgent/tigerAgent/internal/event"
	"github.com/tigerAgent/tigerAgent/internal/lock"
	"github.com/charmbracelet/x/term"
	"github.com/google/uuid"
)

const (
	SchemaVersion = 1
	MaxFileBytes  = int64(20 << 20)
	MaxBackups    = 3
	BatchSize     = 50
	BatchInterval = 100 * time.Millisecond
	LockTimeout   = 2 * time.Second
)

const EnvAppendLog = "ADMAGENT_LOG_APPEND"

var (
	initOnce    sync.Once
	initialized atomic.Bool
	level       = new(slog.LevelVar)
	payload     atomic.Bool
	procName    atomic.Value
	bootID      = uuid.NewString()
	startedAt   = time.Now()
	writer      atomic.Pointer[Writer]
	logDir      atomic.Value
	seq         atomic.Uint64
)

type Health struct {
	Dropped uint64 `json:"dropped"`
	Errors  uint64 `json:"errors"`
	Healthy bool   `json:"healthy"`
}

func Boot() string { return bootID }
func ProcessToken() string {
	return Hash(Boot() + "/" + strconv.Itoa(os.Getpid()) + "/" + startedAt.Format(time.RFC3339Nano))
}
func PID() int             { return os.Getpid() }
func Level() slog.Level    { return level.Level() }
func PayloadEnabled() bool { return payload.Load() }

func SetLevel(v slog.Level, source string) {
	old := level.Level()
	level.Set(v)
	Emit(slog.LevelInfo, "log.level", "log.level.change", "Log level changed", map[string]any{"from": old.String(), "to": v.String(), "source": source}, Trace{})
}

func SetPayload(enabled bool, source, reason string) {
	payload.Store(enabled)
	evt := "log.payload.disabled"
	if enabled {
		evt = "log.payload.enabled"
	}
	Emit(slog.LevelInfo, "log", evt, "Payload logging changed", map[string]any{"source": source, "reason": reason}, Trace{})
}

func Setup(logFile string, debug bool, ws ...io.Writer) {
	SetupWithRole(logFile, "admAgent-server", debug, ws...)
}

func SetupWithRole(logFile string, role string, debug bool, ws ...io.Writer) {
	initOnce.Do(func() {
		procName.Store(role)
		if debug {
			level.Set(slog.LevelDebug)
		}
		if v := os.Getenv("ADMAGENT_LOG_LEVEL"); !debug && v != "" {
			if parsed, err := parseLevel(v); err == nil {
				level.Set(parsed)
			}
		}
		if strconvBool(os.Getenv("ADMAGENT_LOG_PAYLOAD")) {
			payload.Store(true)
		}
		w, err := NewWriter(logFile, role)
		if err != nil {
			fmt.Fprintf(os.Stderr, "log writer unavailable: %v\n", err)
			return
		}
		writer.Store(w)
		if dir := filepath.Dir(logFile); dir != "" {
			logDir.Store(dir)
		}
		installCrashOutput(logFile)
		var handlers []slog.Handler
		handlers = append(handlers, NewHandler(role))
		for _, out := range ws {
			if out == nil {
				continue
			}
			if f, ok := out.(term.File); ok && term.IsTerminal(f.Fd()) {
				handlers = append(handlers, slog.NewTextHandler(out, &slog.HandlerOptions{Level: level, AddSource: true}))
			} else {
				handlers = append(handlers, slog.NewJSONHandler(out, &slog.HandlerOptions{Level: level, AddSource: true}))
			}
		}
		slog.SetDefault(slog.New(slog.NewMultiHandler(handlers...)))
		initialized.Store(true)
		Emit(slog.LevelInfo, "log.writer", "log.writer.start", "Log writer started", map[string]any{
			"log_dir": filepath.Dir(logFile), "file": filepath.Base(logFile), "level": level.Level().String(),
			"payload_enabled": payload.Load(), "schema": SchemaVersion,
		}, Trace{})
	})
}

func Initialized() bool { return initialized.Load() }
func LogPath() string {
	if w := writer.Load(); w != nil {
		return w.Path
	}
	return config.GlobalLogPath()
}
func WriterHealth() Health {
	if w := writer.Load(); w != nil {
		return w.Health()
	}
	return Health{Healthy: false}
}
func Flush(timeout time.Duration) error {
	w := writer.Load()
	if w == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return w.Flush(ctx)
}

type Writer struct {
	Path    string
	role    string
	queue   chan record
	done    chan struct{}
	flush   chan chan error
	mu      sync.Mutex
	lastErr error
	dropped atomic.Uint64
	errors  atomic.Uint64
	closed  atomic.Bool
}

type record struct {
	data   []byte
	urgent bool
}

func NewWriter(path, role string) (*Writer, error) {
	if path == "" {
		return nil, errors.New("empty log path")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	if err := f.Close(); err != nil {
		return nil, err
	}
	w := &Writer{Path: path, role: role, queue: make(chan record, 4096), done: make(chan struct{}), flush: make(chan chan error)}
	go w.run()
	return w, nil
}

func (w *Writer) Health() Health {
	return Health{Dropped: w.dropped.Load(), Errors: w.errors.Load(), Healthy: w.errors.Load() == 0 && !w.closed.Load()}
}

func (w *Writer) Enqueue(data []byte, urgent bool) {
	if w.closed.Load() {
		w.dropped.Add(1)
		return
	}
	copyData := append([]byte(nil), data...)
	if len(copyData) == 0 || copyData[len(copyData)-1] != '\n' {
		copyData = append(copyData, '\n')
	}
	select {
	case w.queue <- record{data: copyData, urgent: urgent}:
	default:
		w.dropped.Add(1)
	}
}

func (w *Writer) Flush(ctx context.Context) error {
	if w.closed.Load() {
		return nil
	}
	done := make(chan error, 1)
	select {
	case w.flush <- done:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (w *Writer) Close() error {
	if !w.closed.CompareAndSwap(false, true) {
		return nil
	}
	close(w.queue)
	<-w.done
	return nil
}

func (w *Writer) run() {
	defer close(w.done)
	ticker := time.NewTicker(BatchInterval)
	defer ticker.Stop()
	batch := make([]record, 0, BatchSize)
	flush := func() {
		if len(batch) == 0 {
			return
		}
		data := make([]byte, 0)
		for _, r := range batch {
			data = append(data, r.data...)
		}
		if err := w.appendLocked(data); err != nil {
			w.lastErr = err
			w.errors.Add(1)
			w.dropped.Add(uint64(len(batch)))
			fmt.Fprintf(os.Stderr, "log write failed: %v\n", err)
		} else {
			w.lastErr = nil
		}
		batch = batch[:0]
	}
	for {
		select {
		case r, ok := <-w.queue:
			if !ok {
				flush()
				return
			}
			batch = append(batch, r)
			if r.urgent || len(batch) >= BatchSize {
				flush()
			}
		case <-ticker.C:
			flush()
		case done := <-w.flush:
			for {
				select {
				case r, ok := <-w.queue:
					if !ok {
						flush()
						done <- w.lastErr
						goto flushed
					}
					batch = append(batch, r)
				default:
					flush()
					done <- w.lastErr
					goto flushed
				}
			}
		}
	flushed:
	}
}

func (w *Writer) appendLocked(data []byte) error {
	ctx, cancel := context.WithTimeout(context.Background(), LockTimeout)
	defer cancel()
	release, err := lock.File(ctx, w.Path+".lock")
	if err != nil {
		return err
	}
	defer release()
	f, err := os.OpenFile(w.Path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	info, statErr := f.Stat()
	if statErr != nil {
		f.Close()
		return statErr
	}
	if info.Size() >= MaxFileBytes {
		if err := f.Close(); err != nil {
			return err
		}
		if err := rotate(w.Path); err != nil {
			return err
		}
		f, err = os.OpenFile(w.Path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return err
		}
	}
	_, writeErr := f.Write(data)
	closeErr := f.Close()
	if writeErr != nil {
		return writeErr
	}
	return closeErr
}

func rotate(path string) error {
	if err := os.Remove(path + ".4"); err != nil && !os.IsNotExist(err) {
		return err
	}
	for i := MaxBackups; i >= 1; i-- {
		from := path
		if i > 1 {
			from = fmt.Sprintf("%s.%d", path, i-1)
		}
		to := fmt.Sprintf("%s.%d", path, i)
		if err := os.Rename(from, to); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

func parseLevel(v string) (slog.Level, error) {
	switch strings.ToLower(v) {
	case "debug":
		return slog.LevelDebug, nil
	case "info":
		return slog.LevelInfo, nil
	case "warn", "warning":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	default:
		return slog.LevelInfo, fmt.Errorf("invalid log level %q", v)
	}
}

func ProcessStart(role string, attrs map[string]any) {
	procName.Store(role)
	if attrs == nil {
		attrs = map[string]any{}
	}
	attrs["proc_start_token"] = ProcessToken()
	Emit(slog.LevelInfo, "proc", "proc.start", "Process started", attrs, Trace{})
}
func ProcessExit(reason string, activeTurns int) {
	Emit(slog.LevelInfo, "proc", "proc.exit", "Process exiting", map[string]any{"reason": reason, "uptime_ms": time.Since(startedAt).Milliseconds(), "active_turns": activeTurns}, Trace{})
	_ = Flush(2 * time.Second)
}
func Heartbeat(activeTurns int) {
	if activeTurns > 0 {
		Emit(slog.LevelInfo, "proc", "proc.heartbeat", "Process heartbeat", map[string]any{"active_turns": activeTurns}, Trace{})
	}
}

func WritePanic(component string, rec any, stack []byte) {
	if w := writer.Load(); w != nil {
		Emit(slog.LevelError, component, "proc.panic", "Process panic", map[string]any{"component": component, "stack": string(stack), "panic_kind": fmt.Sprintf("%T", rec), "sensitive": true}, Trace{})
		_ = Flush(2 * time.Second)
		return
	}
	_ = WritePanicTo(LogPath(), component, rec, stack)
}

func WritePanicTo(path, component string, rec any, stack []byte) error {
	e := NewEvent(slog.LevelError, component, "proc.panic", "Process panic")
	e.Attrs = map[string]any{"component": component, "stack": string(stack), "panic_kind": fmt.Sprintf("%T", rec), "sensitive": true}
	return appendEventFile(path, e)
}

func appendEventFile(path string, e *Event) error {
	data, err := e.JSON()
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	if _, err = f.Write(append(data, '\n')); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// installCrashOutput keeps fatal runtime output on stderr. Writing it into
// admAgent.jsonl would append raw multi-line crash text and corrupt the JSONL,
// so the desktop sidecar captures stderr as sensitive raw.line records instead.
func installCrashOutput(_ string) {
	if err := debug.SetCrashOutput(os.Stderr, debug.CrashOptions{}); err != nil {
		fmt.Fprintf(os.Stderr, "log crash output unavailable: %v\n", err)
	}
}

func RecoverPanic(name string, cleanup func()) {
	if r := recover(); r != nil {
		event.Error(r, "panic", true, "name", name)
		WritePanic(name, r, debug.Stack())
		if cleanup != nil {
			cleanup()
		}
	}
}

func Hash(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:16])
}

func KnownFlags(args []string) []string {
	var flags []string
	for _, arg := range args {
		if strings.HasPrefix(arg, "-") {
			name, _, _ := strings.Cut(arg, "=")
			flags = append(flags, name)
		}
	}
	return flags
}

func Runtime() string { return runtime.Version() }

func Emit(lvl slog.Level, comp, evt, msg string, attrs map[string]any, trace Trace) {
	e := NewEvent(lvl, comp, evt, msg)
	e.Trace = trace
	e.Attrs = attrs
	data, err := e.JSON()
	if err != nil {
		return
	}
	urgent := lvl >= slog.LevelWarn || strings.HasPrefix(evt, "proc.") || evt == "agent.turn.start" || evt == "agent.turn.end" || evt == "tool.call.start" || evt == "tool.call.end"
	if w := writer.Load(); w != nil {
		w.Enqueue(data, urgent)
	}
}

func strconvBool(v string) bool { b, _ := strconv.ParseBool(v); return b }

package log

import (
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/charmbracelet/x/term"
	"github.com/tigerAgent/tigerAgent/internal/config"
	"github.com/tigerAgent/tigerAgent/internal/event"
	"gopkg.in/natefinch/lumberjack.v2"
)

// EnvAppendLog, when set, makes Setup keep any existing log content instead
// of starting from an empty file. Client-spawned servers set it because the
// client truncated the shared log at its own startup and anything written
// since (e.g. stale-socket diagnostics) must survive the server's init.
const EnvAppendLog = "TIGERAGENT_LOG_APPEND"

// panicLogName is the dedicated panic dump file, kept in the same directory
// as tigerAgent.log. It is append-only and never truncated at startup: the
// runtime's fatal crash output is the only record of an unrecovered panic,
// and the regular log's startup reset would otherwise erase it within seconds
// of the automatic server restart.
const panicLogName = "tigerAgent-panic.log"

// maxPanicLogBytes bounds the append-only panic file. Crashes are rare, so
// this only ever fires after pathological repetition; the previous file is
// kept as <name>.prev instead of being deleted.
const maxPanicLogBytes = 8 << 20

var (
	initOnce    sync.Once
	initialized atomic.Bool
	// logDir is the directory of the configured main log; PanicLogPath falls
	// back to the platform cache dir when Setup has not run (tests, early
	// startup panics).
	logDir atomic.Value
)

func Setup(logFile string, debug bool, ws ...io.Writer) {
	initOnce.Do(func() {
		// Every service start begins from a clean file: the log is shared
		// by all modes (local, client, server), so older runs would
		// otherwise accumulate forever.
		prepareLogFile(logFile)
		if dir := filepath.Dir(logFile); dir != "" && dir != "." {
			logDir.Store(dir)
		}
		// Route fatal runtime crashes (unrecovered panics, runtime throws)
		// to the dedicated panic file. recover() cannot catch those, and a
		// desktop-spawned server has no visible stderr, so otherwise the
		// stack is lost entirely.
		installCrashOutput()

		logRotator := &lumberjack.Logger{
			Filename:   logFile,
			MaxSize:    10,    // Max size in MB
			MaxBackups: 0,     // Number of backups
			MaxAge:     30,    // Days
			Compress:   false, // Enable compression
		}

		level := slog.LevelInfo
		if debug {
			level = slog.LevelDebug
		}

		// Reformat the default `time` field into a detailed, human-readable
		// layout (year-month-day hour:minute:second.millis, local tz) so each
		// log line carries an unambiguous timestamp at the front for triage.
		opts := &slog.HandlerOptions{
			Level:     level,
			AddSource: true,
			ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
				if a.Key == slog.TimeKey {
					if t, ok := a.Value.Any().(time.Time); ok {
						a.Value = slog.StringValue(t.Format("2006-01-02 15:04:05.000"))
					}
				}
				return a
			},
		}

		var handlers []slog.Handler
		handlers = append(handlers, slog.NewJSONHandler(logRotator, opts))

		for _, w := range ws {
			if w == nil {
				continue
			}
			if f, ok := w.(term.File); ok && term.IsTerminal(f.Fd()) {
				handlers = append(handlers, slog.NewTextHandler(w, opts))
			} else {
				handlers = append(handlers, slog.NewJSONHandler(w, opts))
			}
		}

		slog.SetDefault(slog.New(slog.NewMultiHandler(handlers...)))
		initialized.Store(true)
	})
}

func Initialized() bool {
	return initialized.Load()
}

// prepareLogFile truncates the file so the current run starts clean. It is a
// no-op when EnvAppendLog is set to a truthy value, which spawned servers use
// to preserve what their parent client already wrote. Failures are ignored:
// the rotating writer reports its own errors when it opens the file.
func prepareLogFile(logFile string) {
	if v, _ := strconv.ParseBool(os.Getenv(EnvAppendLog)); v {
		return
	}
	resetLogFile(logFile)
}

// resetLogFile truncates the log file, creating missing parent directories
// first.
func resetLogFile(logFile string) {
	if dir := filepath.Dir(logFile); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return
		}
	}
	f, err := os.OpenFile(logFile, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return
	}
	_ = f.Close()
}

// PanicLogPath returns the dedicated panic dump file. It lives next to the
// configured main log so both are found in one place, and falls back to the
// platform cache dir when Setup has not run yet (early startup panics, tests).
func PanicLogPath() string {
	if dir, ok := logDir.Load().(string); ok && dir != "" {
		return filepath.Join(dir, panicLogName)
	}
	return filepath.Join(config.GlobalCacheDir(), panicLogName)
}

// WritePanic appends one panic record (recovered or fatal) to the dedicated
// panic file. Failures are silent by design: it is called from panic handlers
// where there is nothing useful left to do.
func WritePanic(component string, rec any, stack []byte) {
	_ = WritePanicTo(PanicLogPath(), component, rec, stack)
}

// WritePanicTo is WritePanic with an explicit path, so tests can use a temp
// file instead of the user's cache directory.
func WritePanicTo(path, component string, rec any, stack []byte) error {
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	rotatePanicLogIfNeeded(path)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = fmt.Fprintf(f,
		"===== %s panic in %s =====\nvalue: %v\n\n%s\n",
		time.Now().Format("2006-01-02 15:04:05.000"), component, rec, stack)
	return err
}

// rotatePanicLogIfNeeded renames an oversized panic file to <name>.prev so the
// append-only file cannot grow without bound after repeated crashes.
func rotatePanicLogIfNeeded(path string) {
	info, err := os.Stat(path)
	if err != nil || info.Size() < maxPanicLogBytes {
		return
	}
	prev := path + ".prev"
	_ = os.Remove(prev)
	_ = os.Rename(path, prev)
}

// installCrashOutput wires the Go runtime's fatal crash output (unrecovered
// panics, runtime throws such as "concurrent map read and map write", stack
// exhaustion) to the panic file. The slog handler never sees those: the runtime
// prints the stack to stderr and exits, and a GUI-spawned server's stderr is
// discarded. SetCrashOutput duplicates the descriptor, so the file is closed
// immediately after.
func installCrashOutput() {
	path := PanicLogPath()
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	// Marker separating runs: crash dumps carry no timestamp of their own.
	fmt.Fprintf(f, "===== %s process start pid=%d =====\n",
		time.Now().Format("2006-01-02 15:04:05.000"), os.Getpid())
	if err := debug.SetCrashOutput(f, debug.CrashOptions{}); err != nil {
		_ = f.Close()
		return
	}
	_ = f.Close()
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

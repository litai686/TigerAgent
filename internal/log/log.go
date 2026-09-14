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

	"github.com/admAgent/admAgent/internal/event"
	"github.com/charmbracelet/x/term"
	"gopkg.in/natefinch/lumberjack.v2"
)

// EnvAppendLog, when set, makes Setup keep any existing log content instead
// of starting from an empty file. Client-spawned servers set it because the
// client truncated the shared log at its own startup and anything written
// since (e.g. stale-socket diagnostics) must survive the server's init.
const EnvAppendLog = "ADMAGENT_LOG_APPEND"

var (
	initOnce    sync.Once
	initialized atomic.Bool
)

func Setup(logFile string, debug bool, ws ...io.Writer) {
	initOnce.Do(func() {
		// Every service start begins from a clean file: the log is shared
		// by all modes (local, client, server), so older runs would
		// otherwise accumulate forever.
		prepareLogFile(logFile)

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

func RecoverPanic(name string, cleanup func()) {
	if r := recover(); r != nil {
		event.Error(r, "panic", true, "name", name)

		// Create a timestamped panic log file
		timestamp := time.Now().Format("20060102-150405")
		filename := fmt.Sprintf("admAgent-panic-%s-%s.log", name, timestamp)

		file, err := os.Create(filename)
		if err == nil {
			defer file.Close()

			// Write panic information and stack trace
			fmt.Fprintf(file, "Panic in %s: %v\n\n", name, r)
			fmt.Fprintf(file, "Time: %s\n\n", time.Now().Format(time.RFC3339))
			fmt.Fprintf(file, "Stack Trace:\n%s\n", debug.Stack())

			// Execute cleanup function if provided
			if cleanup != nil {
				cleanup()
			}
		}
	}
}

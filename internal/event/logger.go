package event

import (
	"fmt"
	"log/slog"

	"github.com/posthog/posthog-go"
)

var _ posthog.Logger = logger{}

type logger struct{}

func (logger) Debugf(format string, args ...any) {
	// Intentionally dropped. This is the PostHog analytics client's internal
	// transport chatter (event buffering, interval flushes, "response 200 OK",
	// etc.). It carries no troubleshooting value for tigerAgent itself and, under
	// --debug, floods the log so the actual agent-loop flow is hard to follow.
	// Warnf/Errorf/Logf are kept so genuine analytics problems still surface.
	_ = format
	_ = args
}

func (logger) Logf(format string, args ...any) {
	slog.Info(fmt.Sprintf(format, args...))
}

func (logger) Warnf(format string, args ...any) {
	slog.Warn(fmt.Sprintf(format, args...))
}

func (logger) Errorf(format string, args ...any) {
	slog.Error(fmt.Sprintf(format, args...))
}

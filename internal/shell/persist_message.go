package shell

import (
	"context"
	"log/slog"
	"strings"

	"github.com/tigerAgent/tigerAgent/internal/message"
)

func PersistOutput(
	ctx context.Context,
	messages message.Service,
	sessionID, command, output string,
	exitCode int,
) error {
	if sessionID == "" {
		return nil
	}

	_, err := messages.Create(ctx, sessionID, message.CreateMessageParams{
		Role: message.User,
		Parts: []message.ContentPart{message.ShellCommand{
			Command:  command,
			Output:   output,
			ExitCode: exitCode,
		}},
	})
	if err != nil && strings.Contains(err.Error(), "FOREIGN KEY constraint failed") {
		slog.Debug(
			"Skipping shell command persistence: session no longer exists",
			"session_id", sessionID,
		)
		return nil
	}
	return err
}

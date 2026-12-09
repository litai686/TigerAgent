package tools

import (
	"context"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/tigerAgent/tigerAgent/internal/executil"
	"github.com/tigerAgent/tigerAgent/internal/log"
)

var getRg = sync.OnceValue(func() string {
	if testing.Testing() {
		return ""
	}
	path, err := exec.LookPath("rg")
	if err != nil {
		if log.Initialized() {
			slog.Warn("Ripgrep (rg) not found in $PATH. Some grep features might be limited or slower.")
		}
		return ""
	}
	return path
})

func getRgCmd(ctx context.Context, globPattern string) *exec.Cmd {
	name := getRg()
	if name == "" {
		return nil
	}
	// Note: we intentionally do not pass -L (follow symlinks). Following
	// symlinks lets rg escape the search root (into module caches, the nix
	// store, $HOME, etc.) and chase cycles, which pins all cores and can
	// hang. This keeps glob scoped to the tree it was pointed at, matching
	// the grep search command.
	args := []string{"--files", "--null"}
	if globPattern != "" {
		if !filepath.IsAbs(globPattern) && !strings.HasPrefix(globPattern, "/") {
			globPattern = "/" + globPattern
		}
		args = append(args, "--glob", globPattern)
	}
	return executil.CommandContext(ctx, name, args...)
}

func getRgSearchCmd(ctx context.Context, pattern, path string, opts grepOptions) *exec.Cmd {
	name := getRg()
	if name == "" {
		return nil
	}
	// --json gives one record per match with byte offsets; -H/-n keep file
	// names and line numbers. -e keeps patterns that start with "-" from
	// being parsed as flags, and "--" ends option parsing before the path.
	args := []string{"--json", "-H", "-n", "--no-messages"}
	if opts.include != "" {
		args = append(args, "--glob", opts.include)
	}
	for _, fileType := range opts.fileTypes {
		args = append(args, "--type", fileType)
	}
	// Only add ignore files if they exist. Passing them explicitly makes the
	// ignore rules apply outside a git checkout too.
	for _, ignoreFile := range []string{".gitignore", ".tigerAgentignore"} {
		ignorePath := filepath.Join(path, ignoreFile)
		if _, err := os.Stat(ignorePath); err == nil {
			args = append(args, "--ignore-file", ignorePath)
		}
	}
	args = append(args, "-e", pattern, "--", path)

	return executil.CommandContext(ctx, name, args...)
}

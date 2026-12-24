package tools

import (
	"fmt"
	"path/filepath"
	"time"

	"github.com/tigerAgent/tigerAgent/internal/filetracker"
)

const parallelWriteNoteWindow = 2 * time.Minute

func parallelWriteNote(ft filetracker.Service, sessionID, path string) string {
	if ft == nil || sessionID == "" || path == "" {
		return ""
	}
	other, at, ok := ft.LastWriteBy(path)
	if !ok || other == sessionID {
		return ""
	}
	ago := time.Since(at)
	if ago < 0 || ago > parallelWriteNoteWindow {
		return ""
	}
	return fmt.Sprintf(
		"\nNote: another session wrote %s %s ago (sessions in this working directory can run in parallel); re-read it before relying on its previous content.\n",
		filepath.Base(path), ago.Round(time.Second))
}

package tools

import (
	"fmt"
	"path/filepath"
	"time"

	"github.com/tigerAgent/tigerAgent/internal/filetracker"
)

// parallelWriteNoteWindow is how recently another session must have written a
// file for the note below to be attached to a tool result.
const parallelWriteNoteWindow = 2 * time.Minute

// parallelWriteNote reports that another session wrote path very recently, for
// tools that are about to write the same file.
//
// Context: several sessions can share one working directory (the desktop
// client's parallel-sessions mode, tool sub-agents). The mtime guard only
// forces a re-read of files that changed after *this* session's last read, so a
// session that read the file after a sibling's write — or a file touched by
// bash, which registers nothing at all — can still be rewritten and quietly
// lose the sibling's change. This note is the soft signal for that case: it
// rides along in the tool result so the model can re-read the file before
// relying on it. It is deliberately never an error: the same session writing a
// file another session finished with earlier is a normal, legitimate sequence.
//
// Callers must compute it *before* recording their own write (RecordWrite
// replaces the mark for that path).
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

package version

import (
	"os"
	"strconv"
)

// Version is the application version. It is a plain global string of the
// form "v0.0.1-<short-git-hash>" and is written into this file at build
// time by build.ps1 (Windows) / build.sh (Linux, macOS). The committed
// default below is used for `go run` / `go build` without the scripts.
var Version = "v0.0.1-dev"

var (
	Commit  = "unknown"
	// BuildID is a unique identifier for this build. For release builds it
	// equals Commit; for development builds (go run / go build without
	// ldflags) it is derived from the executable's modification time, which
	// changes on every recompilation.
	BuildID = ""
)

func init() {
	// Derive BuildID when not set via ldflags.
	if BuildID == "" {
		BuildID = deriveBuildID()
	}
}

// deriveBuildID uses the running executable's modification time as a unique
// build fingerprint. This changes on every recompilation (including `go run`),
// making it reliable for detecting stale servers during development.
func deriveBuildID() string {
	exe, err := os.Executable()
	if err != nil {
		return "unknown"
	}
	fi, err := os.Stat(exe)
	if err != nil {
		return "unknown"
	}
	return strconv.FormatInt(fi.ModTime().UnixNano(), 36)
}

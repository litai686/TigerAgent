package version

import (
	"os"
	"os/exec"
	"strconv"
	"strings"
)

// Version is the application version. In CI/release builds it is set via
// ldflags (-X github.com/admAgent/admAgent/internal/version.Version=...).
// For local builds it is derived in init() as "v0.0.2-<git-short-hash>".
var Version string

var (
	Commit = "unknown"
	// BuildID is a unique identifier for this build. For release builds it
	// equals Commit; for development builds (go run / go build without
	// ldflags) it is derived from the executable's modification time, which
	// changes on every recompilation.
	BuildID = ""
)

func init() {
	if Version == "" {
		Version = "v0.1.3"
		if out, err := exec.Command("git", "rev-parse", "--short=6", "HEAD").Output(); err == nil {
			hash := strings.TrimSpace(string(out))
			Version += "-" + hash
		}
	} else if Commit != "" && Commit != "unknown" && !strings.Contains(Version, "-") {
		short := Commit
		if len(short) > 7 {
			short = short[:7]
		}
		Version += "-" + short
	}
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

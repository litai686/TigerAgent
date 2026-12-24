package version

import (
	"context"
	"os"
	"strconv"
	"strings"

	"github.com/tigerAgent/tigerAgent/internal/executil"
)

var Version string

var (
	Commit  = "unknown"
	BuildID = ""
)

func init() {
	if Version == "" {
		Version = "0.1.2"
		hash := ""
		if Commit != "" && Commit != "unknown" {
			hash = Commit
		} else if out, err := executil.CommandContext(context.Background(), "git", "rev-parse", "--short=6", "HEAD").Output(); err == nil {
			hash = strings.TrimSpace(string(out))
		}
		if hash != "" {
			if len(hash) > 6 {
				hash = hash[:6]
			}
			Version += "-" + hash
		}
	} else if Commit != "" && Commit != "unknown" && !strings.Contains(Version, "-") {
		short := Commit
		if len(short) > 6 {
			short = short[:6]
		}
		Version += "-" + short
	}
	if BuildID == "" {
		BuildID = deriveBuildID()
	}
}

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

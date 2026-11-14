//go:build darwin

package sysinfo

import (
	"os/exec"
	"regexp"
	"strconv"
	"strings"
)

var vmStatPageSizeRe = regexp.MustCompile(`page size of (\d+) bytes`)

// osMemory reports total physical memory via sysctl and used memory from
// vm_stat: active + wired + compressor, the closest match to Activity
// Monitor's "Memory Used" that needs no extra sampling daemon.
func osMemory() (total, used uint64) {
	out, err := exec.Command("sysctl", "-n", "hw.memsize").Output()
	if err != nil {
		return 0, 0
	}
	total, err = strconv.ParseUint(strings.TrimSpace(string(out)), 10, 64)
	if err != nil {
		return 0, 0
	}

	vmOut, err := exec.Command("vm_stat").Output()
	if err != nil {
		return total, 0
	}
	text := string(vmOut)
	pageSize := uint64(0)
	if m := vmStatPageSizeRe.FindStringSubmatch(text); m != nil {
		pageSize, _ = strconv.ParseUint(m[1], 10, 64)
	}
	if pageSize == 0 {
		return total, 0
	}

	var pages uint64
	for _, line := range strings.Split(text, "\n") {
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		switch strings.TrimSpace(key) {
		case "Pages active", "Pages wired down", "Pages occupied by compressor":
			fields := strings.Fields(strings.TrimSuffix(strings.TrimSpace(value), "."))
			if len(fields) == 0 {
				continue
			}
			if n, err := strconv.ParseUint(fields[0], 10, 64); err == nil {
				pages += n
			}
		}
	}
	used = pages * pageSize
	if used > total {
		used = total
	}
	return total, used
}

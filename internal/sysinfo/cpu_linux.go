//go:build linux

package sysinfo

import (
	"os"
	"strconv"
	"strings"
)

// readCPUTimes returns the aggregate (total, idle+io wait) jiffies from
// /proc/stat.
func readCPUTimes() (total, idle uint64, ok bool) {
	data, err := os.ReadFile("/proc/stat")
	if err != nil {
		return 0, 0, false
	}
	for _, line := range strings.Split(string(data), "\n") {
		if !strings.HasPrefix(line, "cpu ") {
			continue
		}
		fields := strings.Fields(line)[1:]
		for i, field := range fields {
			value, err := strconv.ParseUint(field, 10, 64)
			if err != nil {
				continue
			}
			total += value
			if i == 3 || i == 4 { // idle + iowait
				idle += value
			}
		}
		return total, idle, total > 0
	}
	return 0, 0, false
}

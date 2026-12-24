package tools

import (
	"runtime"
	"slices"
	"strings"
)

var safeCommands = []string{
	"cal",
	"date",
	"df",
	"du",
	"echo",
	"env",
	"free",
	"groups",
	"hostname",
	"id",
	"ls",
	"nice",
	"nohup",
	"printenv",
	"ps",
	"pwd",
	"set",
	"time",
	"timeout",
	"top",
	"type",
	"uname",
	"unset",
	"uptime",
	"whatis",
	"whereis",
	"which",
	"whoami",
}

var gitReadOnlySubcommands = []string{
	"blame",
	"describe",
	"diff",
	"grep",
	"log",
	"ls-files",
	"ls-remote",
	"rev-parse",
	"shortlog",
	"show",
	"status",
}

var gitBranchPlainFlags = []string{
	"-a", "--all",
	"-r", "--remotes",
	"-v", "-vv", "--verbose",
	"-l", "--list",
	"--show-current",
	"--color", "--no-color",
	"--column", "--no-column",
	"--abbrev", "--no-abbrev",
	"-q", "--quiet",
}

var gitBranchValueFlags = []string{
	"--merged", "--no-merged",
	"--contains", "--no-contains",
	"--points-at",
	"--sort", "--format",
}

var gitTagPlainFlags = []string{
	"--color", "--no-color",
	"--column", "--no-column",
	"-i", "--ignore-case",
	"--omit-empty",
	"-v", "--verbose",
}

var gitTagValueFlags = []string{
	"--contains", "--no-contains",
	"--merged", "--no-merged",
	"--points-at",
	"--sort", "--format",
}

var chainingMetacharacters = []string{
	";",
	"|",
	"&",
	"$(",
	"`",
	"<(",
}

func containsCommandChaining(s string) bool {
	return slices.ContainsFunc(chainingMetacharacters, func(c string) bool {
		return strings.Contains(s, c)
	})
}

const maxSafeWrapperDepth = 4

func isSafeReadOnlyCommand(cmd string) bool {
	if strings.ContainsAny(cmd, "\n\r") {
		return false
	}
	var cleaned []string
	for _, field := range strings.Fields(cmd) {
		if field == "2>&1" {
			continue
		}
		if containsCommandChaining(field) || strings.ContainsRune(field, '>') {
			return false
		}
		cleaned = append(cleaned, field)
	}
	return isSafeCommandFields(cleaned, 0)
}

func isSafeCommandFields(fields []string, depth int) bool {
	if depth > maxSafeWrapperDepth || len(fields) == 0 {
		return false
	}
	name := strings.ToLower(fields[0])
	rest := fields[1:]
	switch name {
	case "env":
		inner, ok := innerEnvCommand(rest)
		if !ok {
			return false
		}
		if len(inner) == 0 {
			return true
		}
		return isSafeCommandFields(inner, depth+1)
	case "nice":
		return isSafeCommandFields(stripNiceFlags(rest), depth+1)
	case "nohup", "time":
		return isSafeCommandFields(rest, depth+1)
	case "timeout":
		return isSafeCommandFields(innerTimeoutCommand(rest), depth+1)
	case "git":
		return isSafeGitCommand(rest)
	}
	return slices.Contains(safeCommands, name)
}

func innerEnvCommand(args []string) ([]string, bool) {
	i := 0
	for i < len(args) {
		a := args[i]
		if a == "--" {
			i++
			break
		}
		if !strings.HasPrefix(a, "-") {
			break
		}
		switch a {
		case "-S", "--split-string":
			return nil, false
		case "-u", "--unset", "-C", "--chdir":
			i += 2
		default:
			i++
		}
	}
	if i >= len(args) {
		return nil, true
	}
	if isAssignment(args[i]) {
		return nil, false
	}
	return args[i:], true
}

func stripNiceFlags(args []string) []string {
	i := 0
	for i < len(args) {
		a := args[i]
		switch {
		case a == "-n" || a == "--adjustment":
			i += 2
			continue
		case strings.HasPrefix(a, "--adjustment="):
			i++
			continue
		case strings.HasPrefix(a, "-") && len(a) > 1 && !strings.HasPrefix(a, "--"):
			i++
			continue
		}
		break
	}
	if i >= len(args) {
		return nil
	}
	return args[i:]
}

func innerTimeoutCommand(args []string) []string {
	i := 0
	for i < len(args) {
		a := args[i]
		if !strings.HasPrefix(a, "-") {
			break
		}
		switch a {
		case "-k", "--kill-after", "-s", "--signal":
			i += 2
		default:
			i++
		}
	}
	if i >= len(args) {
		return nil
	}
	i++
	if i >= len(args) {
		return nil
	}
	return args[i:]
}

var gitReadOnlyUnsafeArgs = []string{
	"--output",
	"--open-files-in-pager",
	"--ext-diff",
	"--exec-path",
}

func gitArgsWriteOrExec(args []string) bool {
	for _, a := range args {
		if strings.HasPrefix(a, "-O") {
			return true
		}
		for _, bad := range gitReadOnlyUnsafeArgs {
			if a == bad || strings.HasPrefix(a, bad+"=") {
				return true
			}
		}
	}
	return false
}

func isSafeGitCommand(args []string) bool {
	if len(args) == 0 {
		return true
	}
	sub := args[0]
	rest := args[1:]
	if slices.Contains(gitReadOnlySubcommands, sub) {
		return !gitArgsWriteOrExec(rest)
	}
	switch sub {
	case "branch":
		return gitListArgs(rest, gitBranchPlainFlags, gitBranchValueFlags)
	case "tag":
		return gitTagArgs(rest)
	case "remote":
		return gitRemoteArgs(rest)
	case "config":
		return gitConfigArgs(rest)
	}
	return false
}

func gitListArgs(args, plainFlags, valueFlags []string) bool {
	listMode := len(args) == 0
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "-l" || a == "--list" {
			listMode = true
			continue
		}
		if key, val, ok := strings.Cut(a, "="); ok && val != "" && strings.HasPrefix(key, "--") {
			if slices.Contains(valueFlags, key) || slices.Contains(plainFlags, key) {
				continue
			}
			return false
		}
		if slices.Contains(valueFlags, a) {
			i++
			continue
		}
		if slices.Contains(plainFlags, a) {
			continue
		}
		if listMode && !strings.HasPrefix(a, "-") {
			continue
		}
		return false
	}
	return true
}

func gitTagArgs(args []string) bool {
	filtered := make([]string, 0, len(args))
	for _, a := range args {
		if a == "-n" || (strings.HasPrefix(a, "-n") && isDigits(a[2:])) {
			continue
		}
		filtered = append(filtered, a)
	}
	return gitListArgs(filtered, gitTagPlainFlags, gitTagValueFlags)
}

func gitRemoteArgs(args []string) bool {
	if len(args) == 0 {
		return true
	}
	switch args[0] {
	case "-v", "--verbose", "show", "get-url":
		return true
	}
	return false
}

func gitConfigArgs(args []string) bool {
	for _, a := range args {
		if a == "-l" || a == "--list" || strings.HasPrefix(a, "--get") {
			return true
		}
	}
	return false
}

func isAssignment(s string) bool {
	eq := strings.IndexByte(s, '=')
	if eq <= 0 {
		return false
	}
	name := s[:eq]
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case c == '_':
		case c >= 'a' && c <= 'z':
		case c >= 'A' && c <= 'Z':
		case i > 0 && c >= '0' && c <= '9':
		default:
			return false
		}
	}
	return true
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func init() {
	if runtime.GOOS == "windows" {
		safeCommands = append(
			safeCommands,
			"ipconfig",
			"nslookup",
			"ping",
			"systeminfo",
			"tasklist",
			"where",
		)
	}
}

package tools

import (
	"runtime"
	"slices"
	"strings"
)

var safeCommands = []string{
	// Bash builtins and core utils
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
	"kill",
	"killall",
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

	// Git
	"git blame",
	"git branch",
	"git config --get",
	"git config --list",
	"git describe",
	"git diff",
	"git grep",
	"git log",
	"git ls-files",
	"git ls-remote",
	"git remote",
	"git rev-parse",
	"git shortlog",
	"git show",
	"git status",
	"git tag",
}

var chainingMetacharacters = []string{
	";",
	"|",
	"&&",
	"$(",
	"`",
}

// containsCommandChaining reports whether s contains shell metacharacters
// that enable command chaining or substitution.
func containsCommandChaining(s string) bool {
	return slices.ContainsFunc(chainingMetacharacters, func(c string) bool {
		return strings.Contains(s, c)
	})
}

// planExtraSafeCommands are additional command prefixes treated as read-only
// when validating plan-mode commands segment by segment. They complement
// safeCommands: cd is included because models habitually write
// `cd dir && git log` (it changes no state outside the shell process), the
// rest are common read-only filters used on the right side of pipes.
var planExtraSafeCommands = []string{
	"basename",
	"cat",
	"cd",
	"cut",
	"diff",
	"dirname",
	"file",
	"grep",
	"head",
	"realpath",
	"rg",
	"sort",
	"stat",
	"tail",
	"tr",
	"tree",
	"uniq",
	"wc",
}

// isPlanReadOnlyCommand reports whether a possibly-chained command is safe
// to run in plan (read-only) mode. Unlike the permission-bypass check in
// bash.go, chaining (&&, ||, ;, |, &) is allowed here as long as every
// segment starts with a read-only command. Command substitution and output
// redirection are rejected outright: substitution can hide arbitrary
// commands and redirection creates or truncates files.
func isPlanReadOnlyCommand(cmd string) bool {
	if strings.Contains(cmd, "$(") || strings.Contains(cmd, "`") {
		return false
	}
	// The common stderr merge is harmless; any other `>` may write a file.
	stripped := strings.ReplaceAll(cmd, "2>&1", "")
	if strings.ContainsRune(stripped, '>') {
		return false
	}
	segments := strings.FieldsFunc(stripped, func(r rune) bool {
		return r == ';' || r == '|' || r == '&'
	})
	if len(segments) == 0 {
		return false
	}
	for _, seg := range segments {
		seg = strings.TrimSpace(strings.ToLower(seg))
		if seg == "" {
			continue
		}
		if !hasSafePrefix(seg, safeCommands) && !hasSafePrefix(seg, planExtraSafeCommands) {
			return false
		}
	}
	return true
}

// hasSafePrefix reports whether cmdLower starts with one of the safe command
// prefixes, using the same word-boundary rule as the bash tool's
// permission-bypass check.
func hasSafePrefix(cmdLower string, safe []string) bool {
	for _, s := range safe {
		if strings.HasPrefix(cmdLower, s) {
			if len(cmdLower) == len(s) || cmdLower[len(s)] == ' ' || cmdLower[len(s)] == '-' {
				return true
			}
		}
	}
	return false
}

func init() {
	if runtime.GOOS == "windows" {
		safeCommands = append(
			safeCommands,
			// Windows-specific commands
			"ipconfig",
			"nslookup",
			"ping",
			"systeminfo",
			"tasklist",
			"where",
		)
	}
}

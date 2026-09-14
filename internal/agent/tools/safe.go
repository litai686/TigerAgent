package tools

import (
	"runtime"
	"slices"
	"strings"
)

// safeCommands are single-word programs with no file, process, or repository
// side effects. They are auto-approved when they appear as the command itself
// or as the inner command of a known wrapper (see isSafeReadOnlyCommand).
// Commands with mutating subcommands (git) are deliberately absent: they are
// validated by subcommand instead of by prefix so that e.g. `git branch -d`
// cannot ride in on `git branch`.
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
}

// gitReadOnlySubcommands never mutate the repository or the working tree, so
// any arguments are safe to auto-approve.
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

// gitBranchPlainFlags only list or filter branches.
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

// gitBranchValueFlags filter branches by a value; the value may be passed as
// the next token or attached with "=".
var gitBranchValueFlags = []string{
	"--merged", "--no-merged",
	"--contains", "--no-contains",
	"--points-at",
	"--sort", "--format",
}

// gitTagPlainFlags only list or filter tags.
var gitTagPlainFlags = []string{
	"--color", "--no-color",
	"--column", "--no-column",
	"-i", "--ignore-case",
	"--omit-empty",
	"-v", "--verbose",
}

// gitTagValueFlags filter tags by a value; the value may be passed as the
// next token or attached with "=".
var gitTagValueFlags = []string{
	"--contains", "--no-contains",
	"--merged", "--no-merged",
	"--points-at",
	"--sort", "--format",
}

var chainingMetacharacters = []string{
	";",
	"|",
	"&", // covers && and background &
	"$(",
	"`",
	"<(", // process substitution runs a nested command
}

// containsCommandChaining reports whether s contains shell metacharacters
// that enable command chaining, background execution, substitution, or
// process substitution.
func containsCommandChaining(s string) bool {
	return slices.ContainsFunc(chainingMetacharacters, func(c string) bool {
		return strings.Contains(s, c)
	})
}

// maxSafeWrapperDepth bounds recursive wrapper unwrapping
// (e.g. env timeout 5 nice ls).
const maxSafeWrapperDepth = 4

// isSafeReadOnlyCommand reports whether a command is eligible for
// auto-approval: no chaining/substitution, no output redirection (which can
// create or truncate files), and a known read-only program as the final
// command. Wrapper programs (env, nice, nohup, time, timeout) are unwrapped
// so `timeout 5 ls` stays auto-approved while `timeout 5 rm -rf x` does not.
func isSafeReadOnlyCommand(cmd string) bool {
	// A newline separates commands just like `;` does. Reject it before
	// strings.Fields collapses it into plain argument whitespace.
	if strings.ContainsAny(cmd, "\n\r") {
		return false
	}
	var cleaned []string
	for _, field := range strings.Fields(cmd) {
		// `2>&1` merges stderr into stdout without touching a file; drop it
		// so the ampersand/redirection checks do not flag the common form.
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

// isSafeCommandFields checks the leading command of fields, unwrapping
// wrappers as it goes.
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
			return true // `env` alone (or with options only) prints the environment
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

// innerEnvCommand strips env's options and returns the inner command. ok is
// false when the environment would steer the inner command (NAME=VALUE
// assignments, -S/--split-string): those forms hide what actually runs and
// must go through the permission prompt.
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
			// The real command is hidden inside this string argument;
			// never auto-approve it.
			return nil, false
		case "-u", "--unset", "-C", "--chdir":
			i += 2 // skip the option's value too
		default:
			i++
		}
	}
	if i >= len(args) {
		// `env` alone (or with options only) prints the environment.
		return nil, true
	}
	if isAssignment(args[i]) {
		// env NAME=VALUE cmd steers the command through its environment.
		return nil, false
	}
	return args[i:], true
}

// stripNiceFlags removes nice's own options ("-n 5", "-5", "--adjustment=5")
// and returns the remaining command, or nil when nothing is left.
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
			i++ // "-5" or "-n5"
			continue
		}
		break
	}
	if i >= len(args) {
		return nil
	}
	return args[i:]
}

// innerTimeoutCommand strips timeout's options and its mandatory DURATION
// argument and returns the inner command, or nil when nothing is left.
func innerTimeoutCommand(args []string) []string {
	i := 0
	for i < len(args) {
		a := args[i]
		if !strings.HasPrefix(a, "-") {
			break
		}
		switch a {
		case "-k", "--kill-after", "-s", "--signal":
			i += 2 // option takes a value
		default:
			i++ // value-less option, or attached "=value" form
		}
	}
	if i >= len(args) {
		return nil
	}
	i++ // DURATION
	if i >= len(args) {
		return nil
	}
	return args[i:]
}

// isSafeGitCommand validates a `git` invocation by subcommand. Only
// explicitly read-only subcommands and listing forms are auto-approved;
// branch/tag/remote/config mutations go through the permission prompt.
func isSafeGitCommand(args []string) bool {
	if len(args) == 0 {
		return true // bare `git` prints usage
	}
	sub := args[0]
	rest := args[1:]
	if slices.Contains(gitReadOnlySubcommands, sub) {
		return true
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

// gitListArgs validates arguments for listing-style git subcommands: plain
// flags and value-taking flags are allowed, and positional tokens (patterns)
// only after an explicit -l/--list. Anything else is a candidate mutation
// and is rejected.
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
			i++ // consume the value; a value-less use is still read-only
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

// gitTagArgs validates `git tag`: bare listing, explicit -l/--list (with
// optional patterns), and annotation-printing -n forms are read-only;
// creating, deleting, or signing tags is not.
func gitTagArgs(args []string) bool {
	filtered := make([]string, 0, len(args))
	for _, a := range args {
		if a == "-n" || (strings.HasPrefix(a, "-n") && isDigits(a[2:])) {
			continue // -n / -n5 only print annotation lines
		}
		filtered = append(filtered, a)
	}
	return gitListArgs(filtered, gitTagPlainFlags, gitTagValueFlags)
}

// gitRemoteArgs validates `git remote`: bare listing, -v/--verbose, and the
// read-only `show`/`get-url` subcommands are allowed; add/remove/rename/
// set-url/prune/update go through the prompt.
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

// gitConfigArgs validates `git config`: only explicit read forms (--get*,
// --list) are auto-approved; a bare key or key/value pair may write and is
// not.
func gitConfigArgs(args []string) bool {
	for _, a := range args {
		if a == "-l" || a == "--list" || strings.HasPrefix(a, "--get") {
			return true
		}
	}
	return false
}

// isAssignment reports whether s is a NAME=VALUE environment assignment
// (a valid shell variable name followed by '=').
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

// isDigits reports whether s is non-empty and all ASCII digits.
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
// segment starts with a read-only command. Command substitution, process
// substitution, and output redirection are rejected outright: substitution
// can hide arbitrary commands and redirection creates or truncates files.
func isPlanReadOnlyCommand(cmd string) bool {
	if strings.Contains(cmd, "$(") || strings.Contains(cmd, "`") ||
		strings.Contains(cmd, "<(") || strings.Contains(cmd, ">(") {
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
		seg = strings.TrimSpace(seg)
		if seg == "" {
			continue
		}
		if !isSafeReadOnlyCommand(seg) && !hasSafePrefix(strings.ToLower(seg), planExtraSafeCommands) {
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

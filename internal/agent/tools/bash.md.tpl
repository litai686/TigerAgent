Execute shell commands; long-running commands automatically move to background and return a shell ID.

<cross_platform>
Uses mvdan/sh interpreter (Bash-compatible on all platforms including Windows).
Use forward slashes for paths: "ls C:/foo/bar" not "ls C:\foo\bar".
On Windows these ship built in: cat, chmod, cp, find, gzip, jq, ls, mkdir, mktemp, mv, rm, shasum, tar, touch, xargs. sed/awk/head/tail/wc come from PATH and are often missing - use `node -e` or the grep/view tools instead.
</cross_platform>

<execution_steps>
1. Directory Verification: If creating directories/files, use LS tool to verify parent exists
2. Security Check: {{ if .BannedCommands }}Banned commands ({{ .BannedCommands }}) return error - explain to user. {{ else }}The command deny-list is disabled (options.bash_allow_all): privileged and system commands run unchecked - be deliberate. {{ end }}Safe read-only commands execute without prompts
3. Command Execution: Execute with proper quoting, capture output
4. Auto-Background: Commands exceeding 1 minute (default, configurable via `auto_background_after`) automatically move to background and return shell ID
5. Output Processing: Truncate if exceeds {{ .MaxOutputLength }} characters
6. Return Result: Include errors, metadata with <cwd></cwd> tags
</execution_steps>

<usage_notes>
- Command required, working_dir optional (defaults to current directory)
- IMPORTANT: Use Grep/Glob/Agent tools instead of 'find'/'grep'. Use View/LS tools instead of 'cat'/'head'/'tail'/'ls'
- Chain with ';' or '&&', avoid newlines except in quoted strings
- Each command runs in independent shell (no state persistence between calls)
- Prefer absolute paths over 'cd' (use 'cd' only if user explicitly requests)
{{- if .RgAvailable }}
- Ripgrep (`rg`) is available; prefer it over `grep` for faster, more intuitive searching
{{- end }}
</usage_notes>

<background_execution>
- Set run_in_background=true (never append `&`) to run a command in a separate shell; it returns a shell ID - use job_output to read it and job_kill to stop it.
- Background: servers (npm start, python -m http.server), watch/monitor tasks (npm run watch, tail -f), and anything that does not exit on its own.
- Do NOT background: builds, test suites, git or file operations, short-lived scripts.
</background_execution>

<git>
Commit and pull-request workflows live in the `git-commit` skill: call `view` on its location before running any `git commit` or `gh pr` command and follow it exactly.
Hard limits: never `git push`, never `git config`, no `-i`/interactive modes, no empty commits, rebase always with `-m`, and return an empty response when the user is reading tool output.
{{- if or (eq .Attribution.TrailerStyle "assisted-by") (eq .Attribution.TrailerStyle "co-authored-by") }}
Commit trailer to append verbatim (one blank line after the body):{{ if .Attribution.GeneratedWith }} "💘 Generated with admAgent"{{ end }}{{ if eq .Attribution.TrailerStyle "assisted-by" }} "Assisted-by: admAgent:{{ .ModelID }}"{{ else }} "Co-Authored-By: admAgent <admAgent@charm.land>"{{ end }}
{{- end }}
{{- if .GhAvailable }}
Use the `gh` command for ALL GitHub tasks.
{{- end }}
</git>

<examples>
Good: pytest /foo/bar/tests
Bad: cd /foo/bar && pytest tests
</examples>

Execute shell commands; long-running commands automatically move to background and return a shell ID.

<cross_platform>
Uses mvdan/sh interpreter (Bash-compatible on all platforms including Windows).
Use forward slashes for paths: "ls C:/foo/bar" not "ls C:\foo\bar".
Common shell builtins and core utils available on Windows.
</cross_platform>

<rules>
- Chain with ';' or '&&', avoid newlines except in quoted strings. Each command runs in an independent shell (no state persistence between calls).
- Prefer absolute paths over 'cd' (use 'cd' only if user explicitly requests): `pytest /foo/bar/tests`, not `cd /foo/bar && pytest tests`.
- Use Grep/Glob/Agent tools instead of 'find'/'grep'; View/LS tools instead of 'cat'/'head'/'tail'/'ls'. Before creating directories/files, verify the parent exists with LS.
{{- if .RgAvailable }}
- Ripgrep (`rg`) is available; prefer it over `grep` for faster, more intuitive searching.
{{- end }}
{{- if .BannedCommands }}
- Security check: banned commands ({{ .BannedCommands }}) return an error - explain to the user instead of retrying. Safe read-only commands execute without prompts.
{{- else }}
- Security check: the command deny-list is disabled (options.bash_allow_all) - privileged and system commands run unchecked, be deliberate.
{{- end }}
- Output over {{ .MaxOutputLength }} characters is truncated; prefer targeted reads over dumping whole files.
</rules>

<background_execution>
- Set run_in_background=true (never append `&`) for servers, watchers (npm run watch, tail -f) and anything that does not exit on its own; it returns a shell ID - read it with job_output, stop it with job_kill.
- Do NOT background builds, tests, git or file operations, short-lived scripts. If one still auto-backgrounds (`auto_background_after`), wait with job_output(wait=true) instead of polling every few seconds.
</background_execution>

<git>
Commit and pull-request workflows live in the `git-commit` skill: call `view` on its location before running any `git commit` or `gh pr` command and follow it exactly.
Hard limits: never `git config`, no `-i`/interactive modes, no empty commits, rebase always with `-m`, and return an empty response when the user is reading tool output.
{{- if or (eq .Attribution.TrailerStyle "assisted-by") (eq .Attribution.TrailerStyle "co-authored-by") }}
Commit trailer to append verbatim (one blank line after the body):{{ if .Attribution.GeneratedWith }} "💘 Generated with tigerAgent"{{ end }}{{ if eq .Attribution.TrailerStyle "assisted-by" }} "Assisted-by: tigerAgent:{{ .ModelID }}"{{ else }} "Co-Authored-By: tigerAgent <tigerAgent@charm.land>"{{ end }}
{{- end }}
{{- if .GhAvailable }}
Use the `gh` command for ALL GitHub tasks.
{{- end }}
</git>

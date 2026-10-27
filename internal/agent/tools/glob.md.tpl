Find files by name/pattern (glob syntax); max {{ .MaxResults }} results; skips hidden files and common build directories ({{ .SkippedDirs }}).

Results are capped, so they are NOT exhaustive. The default sort is path (shortest paths first); sort=mtime returns the newest changes first.

Use it when:
- you know (part of) a filename, extension or directory layout and want candidate paths, or
- you want to scope a follow-up grep or view to a subtree.

Do not use it when:
- you need file contents (use grep) or symbol semantics (use lsp_symbols), or
- you already know the exact file (read it with view).

Stop once you have a handful of candidates: read them with view instead of globbing again with near-identical patterns. If two attempts return nothing, widen the path or drop the pattern's directory prefix rather than repeating the same call.

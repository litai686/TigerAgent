List files and directories as a tree; max {{ .MaxFiles }} files. Hidden files and these directories are always skipped: {{ .SkippedDirs }}.

Use it when:
- you are new to a workspace and need the layout, or
- you want to confirm that a directory or file exists before reading it.

Do not use it when:
- you know (part of) a filename (use glob, which is cheaper on large trees), or
- you need file contents (use grep or view).

Keep depth small: start at the top level and descend into the one or two directories that matter instead of listing the whole tree again. If a listing is truncated, pick a narrower path rather than raising the limit.

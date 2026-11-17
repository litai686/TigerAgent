Edit a file by find-and-replace; can also create or delete content. Matching starts exact and falls back to whitespace-tolerant and fuzzy matching (the response notes when a fallback was used, so verify the result). Trailing newlines in `old_string` are ignored, and a match may start and end anywhere inside a line (no need to reproduce the whole line). For renames/moves use bash. For large edits use write.

IMPORTANT — old_string must uniquely identify ONE location:
- `old_string` has to match the file content exactly (including indentation and whitespace) and must appear EXACTLY ONCE in the file. If it appears more than once the edit is rejected with "old_string appears multiple times".
- To guarantee uniqueness, include enough surrounding context — typically a few full lines before and after the change, not just the single line you are changing. Short snippets like `});`, `return null`, `}`, a lone import, or a common value (`true`, `0`, `"local"`) almost always match multiple places; expand them.
- Only when you deliberately want to change every occurrence of an identical string, set `replace_all: true`.

Search file contents by regex or literal text. Returns matches grouped by file with line numbers (max {{ .MaxResults }}; {{ .Timeout }} timeout). Hidden files and common build directories ({{ .SkippedDirs }}) are always skipped.

Use it when you know an exact identifier, string, date, error message or regex, or must list/verify occurrences (every TODO, every caller of a name).

Do not use it when: you do not know the wording (inspect directories with ls/glob, or read the most likely file with view); you need type-level definitions, references or call chains (use lsp_symbols, lsp_definition, lsp_references, lsp_call_hierarchy instead); you already know the file (read it with view).

Results are capped, so they are NOT exhaustive: never conclude "there is nothing else" from a short or truncated answer. Raise the cap with tools.grep.max_results in tigerAgent.json instead of repeating the query, and bound it: set path, include or file_types, use modified_after to skip stale code, use context to capture surrounding lines in the same call. Stop as soon as the evidence answers the question - read the one or two best hits with view rather than grepping again with synonyms.

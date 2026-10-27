Search code across PUBLIC GitHub repositories via Sourcegraph; supports regex, language/repo/file filters, and symbol search (max {{ .MaxResults }} results).

Use it when:
- the question is about how other projects implement something, or
- a dependency's source is not in the workspace.

Never use it to decide what the local workspace contains: it cannot see local files. Use grep, glob or the lsp_* tools for anything local, and web_search for prose documentation.

If two queries return nothing relevant, change the question (another library or symbol name, or an explicit language filter) instead of repeating the same search.

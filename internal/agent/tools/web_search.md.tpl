Search the web via Bing; falls back to Bing's RSS endpoint when the HTML endpoint is rate-limited; returns titles, URLs, and snippets. Follow up with web_fetch to get full page content.
{{- if .GhAvailable }} For GitHub searches when an exact repo name, issue, or link is provided, use `gh search` in bash instead.{{- end }}

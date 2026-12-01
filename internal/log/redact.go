package log

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

var (
	bearerRE    = regexp.MustCompile(`(?i)\b(Bearer|Basic)\s+[A-Za-z0-9._~+/=-]{8,}`)
	jwtRE       = regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\b`)
	keyRE       = regexp.MustCompile(`(?i)\b(sk-[A-Za-z0-9_-]{12,}|gh[pousr]_[A-Za-z0-9]{20,}|AKIA[0-9A-Z]{16})\b`)
	urlSecretRE = regexp.MustCompile(`(?i)([?&](?:key|token|sig|signature|password|secret)=)[^&\s]+`)
	winPathRE   = regexp.MustCompile(`(?i)\b[A-Z]:[\\/][^\s"']+`)
	unixPathRE  = regexp.MustCompile(`(?:^|[\s"'(=])(/(?:[^\s"'()]+/)+[^\s"'()]+)`)
)

func RedactString(s string) string {
	if s == "" {
		return s
	}
	s = bearerRE.ReplaceAllString(s, "$1 [REDACTED]")
	s = jwtRE.ReplaceAllString(s, "[REDACTED_JWT]")
	s = keyRE.ReplaceAllString(s, "[REDACTED_KEY]")
	s = urlSecretRE.ReplaceAllString(s, "$1[REDACTED]")
	if os.Getenv("ADM_LOG_PATHS") != "1" {
		s = winPathRE.ReplaceAllStringFunc(s, func(p string) string { return pathHash(p) })
		s = unixPathRE.ReplaceAllStringFunc(s, func(p string) string {
			prefix := ""
			if len(p) > 0 && p[0] != '/' {
				prefix = p[:1]
				p = p[1:]
			}
			return prefix + pathHash(p)
		})
	}
	return truncateString(s, 2048)
}

func RedactSource(s string) string {
	if s == "" {
		return s
	}
	if os.Getenv("ADM_LOG_PATHS") == "1" {
		return s
	}
	idx := strings.LastIndex(s, "/internal/")
	if idx >= 0 {
		return "internal/" + strings.TrimPrefix(s[idx+1:], "internal/")
	}
	idx = strings.LastIndex(s, "\\internal\\")
	if idx >= 0 {
		return "internal/" + strings.TrimPrefix(s[idx+1:], "internal\\")
	}
	return filepath.ToSlash(filepath.Base(s))
}

func pathHash(p string) string {
	trimmed := strings.TrimRight(p, ".,;:!?)]}")
	return "path_" + Hash(trimmed) + strings.TrimPrefix(p, trimmed)
}

func sensitiveKey(k string) bool {
	k = strings.ToLower(strings.ReplaceAll(k, "-", "_"))
	for _, suffix := range []string{"_hash", "_bytes", "_count", "_id", "_name", "_pct", "_tokens", "_ms", "_code", "_reason", "_source", "_decision", "_flags", "_total"} {
		if strings.HasSuffix(k, suffix) {
			return false
		}
	}
	for _, part := range []string{"password", "passwd", "secret", "api_key", "apikey", "authorization", "cookie", "credential", "private_key", "access_token", "refresh_token", "prompt", "messages", "content", "tool_input", "command", "stdout", "stderr", "body", "raw", "config_value"} {
		if strings.Contains(k, part) {
			return true
		}
	}
	return false
}

func RedactValue(key string, value any) any {
	if sensitiveKey(key) {
		return "[REDACTED]"
	}
	switch v := value.(type) {
	case string:
		return RedactString(v)
	case []string:
		out := make([]string, 0, min(len(v), 20))
		for i, x := range v {
			if i >= 20 {
				break
			}
			out = append(out, RedactString(x))
		}
		return out
	case []any:
		out := make([]any, 0, min(len(v), 20))
		for i, x := range v {
			if i >= 20 {
				break
			}
			out = append(out, RedactValue(key, x))
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, x := range v {
			out[k] = RedactValue(k, x)
		}
		return out
	case map[string]string:
		out := make(map[string]string, len(v))
		for k, x := range v {
			out[k] = fmt.Sprint(RedactValue(k, x))
		}
		return out
	case json.RawMessage:
		return RedactString(string(v))
	case Error:
		v.Text = truncateString(RedactString(v.Text), 500)
		v.Provider = RedactString(v.Provider)
		return v
	case error:
		return RedactString(v.Error())
	case fmt.Stringer:
		return RedactString(v.String())
	default:
		return value
	}
}

func truncateString(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	return s[:maxBytes] + "…[truncated]"
}

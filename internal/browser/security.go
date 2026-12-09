package browser

import (
	"net/url"
	"strings"

	"github.com/tigerAgent/tigerAgent/internal/config"
)

// ValidateURL enforces the configured scheme/host policy before navigation.
func ValidateURL(cfg *config.BrowserConfig, raw string) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return newError(ErrInvalidAction, "url is required", "pass http:// or https:// URL")
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme == "" {
		return newError(ErrInvalidAction, "invalid URL "+truncate(raw, 200), "pass http:// or https:// URL")
	}
	scheme := strings.ToLower(parsed.Scheme)
	switch scheme {
	case "http", "https":
	case "file":
		if cfg == nil || !cfg.AllowFile {
			return newError(ErrFileURLNotAllowed, "file:// URLs are disabled", "set browser.allow_file=true to allow local files")
		}
		return nil
	default:
		return newError(ErrInvalidAction, "unsupported URL scheme "+scheme, "use http:// or https://")
	}

	host := strings.ToLower(parsed.Hostname())
	if host == "" {
		return newError(ErrInvalidAction, "URL has no host", "pass a full URL")
	}
	allowed := allowedHosts(cfg)
	for _, pattern := range allowed {
		if hostMatches(pattern, host) {
			return nil
		}
	}
	return newError(ErrHostNotAllowed, "host "+host+" is not allowed", "add it to browser.allowed_hosts or use a local URL")
}

func allowedHosts(cfg *config.BrowserConfig) []string {
	if cfg == nil || len(cfg.AllowedHosts) == 0 {
		return []string{"localhost", "127.0.0.1", "::1"}
	}
	return cfg.AllowedHosts
}

func hostMatches(pattern, host string) bool {
	pattern = strings.ToLower(strings.TrimSpace(pattern))
	if pattern == "" {
		return false
	}
	if pattern == "*" {
		return true
	}
	if pattern == host {
		return true
	}
	if strings.HasPrefix(pattern, "*.") {
		suffix := strings.TrimPrefix(pattern, "*")
		return strings.HasSuffix(host, suffix) || host == strings.TrimPrefix(pattern, "*.")
	}
	return false
}

// Package httpproxy provides a process-wide, atomically-updated proxy
// configuration that all HTTP clients can reference via Transport.Proxy.
//
// The Proxy callback reads the current state on every request, so config
// reloads (including /config/set hot-reload) take effect immediately
// without rebuilding Transport or Client objects.
package httpproxy

import (
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync/atomic"
)

// state is the current proxy configuration. nil = no proxy configured.
var state atomic.Pointer[proxyState]

type proxyState struct {
	enabled bool
	url     string
	parsed  *url.URL
}

// Set updates the process-wide proxy configuration.
// Called by ConfigStore after each load/reload.
func Set(enabled bool, rawURL string) {
	s := &proxyState{enabled: enabled, url: rawURL}
	if enabled && rawURL != "" {
		if u, err := url.Parse(rawURL); err == nil {
			s.parsed = u
		} else {
			slog.Warn("httpproxy: 代理地址解析失败，代理未生效", "url", rawURL, "err", err)
		}
	}
	state.Store(s)
	if enabled && s.parsed != nil {
		slog.Info("httpproxy: 代理已启用", "url", rawURL)
	} else {
		slog.Info("httpproxy: 代理已禁用")
	}
}

// ProxyFunc returns an http.Transport.Proxy-compatible callback that
// reads the current proxy state on every request. Returns nil (no proxy)
// when proxy is disabled, unconfigured, has an invalid URL, or the target
// is the local machine / a private network address.
func ProxyFunc() func(*http.Request) (*url.URL, error) {
	return func(req *http.Request) (*url.URL, error) {
		s := state.Load()
		if s == nil || !s.enabled || s.parsed == nil {
			return nil, nil
		}
		if isLocalTarget(req.URL) {
			return nil, nil
		}
		slog.Debug("httpproxy: 请求走代理", "method", req.Method, "host", req.URL.Host, "proxy", s.parsed.String())
		return s.parsed, nil
	}
}

// isLocalTarget reports whether the request targets the local machine or a
// private network address. Local model servers (127.0.0.1 / LAN GPU boxes)
// must never be routed through the proxy, otherwise they become unreachable.
func isLocalTarget(u *url.URL) bool {
	host := u.Hostname()
	if host == "" {
		return false
	}
	lower := strings.ToLower(host)
	if lower == "localhost" || strings.HasSuffix(lower, ".localhost") {
		return true
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return false // 域名（如 api.openai.com）走代理
	}
	return addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast()
}

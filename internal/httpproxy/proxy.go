// Package httpproxy provides a process-wide, atomically-updated proxy
// configuration that all HTTP clients can reference via Transport.Proxy.
//
// The Proxy callback reads the current state on every request, so config
// reloads (including /config/set hot-reload) take effect immediately
// without rebuilding Transport or Client objects.
package httpproxy

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync/atomic"
	"time"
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

// Snapshot reports the proxy state currently applied to outbound requests.
// effective is false when the proxy is disabled or its URL cannot be parsed,
// which lets GET /v1/settings distinguish "configured" from "in effect".
func Snapshot() (enabled bool, rawURL string, effective bool) {
	s := state.Load()
	if s == nil {
		return false, "", false
	}
	return s.enabled, s.url, s.enabled && s.parsed != nil
}

// Probe dials targetURL through candidateURL and reports how long the
// request took. It never touches the process-wide proxy state: the caller
// uses it to validate a proxy address before saving it (POST
// /v1/settings/proxy/test).
func Probe(ctx context.Context, candidateURL, targetURL string, timeout time.Duration) (time.Duration, error) {
	proxyURL, err := url.Parse(candidateURL)
	if err != nil {
		return 0, fmt.Errorf("代理地址解析失败: %w", err)
	}
	if proxyURL.Host == "" || proxyURL.Scheme == "" {
		return 0, fmt.Errorf("代理地址缺少协议或主机: %s", candidateURL)
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = http.ProxyURL(proxyURL)
	client := &http.Client{Transport: transport, Timeout: timeout}

	start := time.Now()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return 0, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	if resp.StatusCode >= 400 {
		return 0, fmt.Errorf("代理可达但目标返回 HTTP %d", resp.StatusCode)
	}
	return time.Since(start), nil
}

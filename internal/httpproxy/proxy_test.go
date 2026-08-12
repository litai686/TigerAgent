package httpproxy

import (
	"net/http"
	"net/url"
	"testing"
)

func TestProxyFunc_LocalTargetsBypass(t *testing.T) {
	Set(true, "http://127.0.0.1:7890")
	pf := ProxyFunc()

	bypass := []string{
		"http://127.0.0.1:8080/v1/chat/completions", // 本地 llama-server
		"http://localhost:11434/v1",
		"http://mybox.localhost:8080/v1",
		"http://192.168.1.10:8080/v1", // 局域网 GPU 机器
		"http://10.0.0.5:8080/v1",
		"http://172.16.3.2:8080/v1",
		"http://[::1]:8080/v1",
		"http://169.254.1.1:8080/v1",
		"http://[fe80::1]:8080/v1",
	}
	for _, raw := range bypass {
		req, _ := http.NewRequest(http.MethodGet, raw, nil)
		if got, _ := pf(req); got != nil {
			t.Errorf("%s: 期望直连，实际走代理 %s", raw, got)
		}
	}

	through := []string{
		"https://api.openai.com/v1/chat/completions",
		"https://hf-mirror.com/foo",
		"http://example.com/x",
	}
	for _, raw := range through {
		req, _ := http.NewRequest(http.MethodGet, raw, nil)
		got, err := pf(req)
		if err != nil {
			t.Fatalf("%s: err=%v", raw, err)
		}
		if got == nil {
			t.Errorf("%s: 期望走代理，实际直连", raw)
		}
	}
}

func TestProxyFunc_DisabledOrEmpty(t *testing.T) {
	pf := ProxyFunc()
	req, _ := http.NewRequest(http.MethodGet, "https://api.openai.com/v1", nil)

	Set(false, "http://127.0.0.1:7890")
	if got, _ := pf(req); got != nil {
		t.Error("禁用时代理不应生效")
	}

	Set(true, "")
	if got, _ := pf(req); got != nil {
		t.Error("空地址时代理不应生效")
	}

	Set(true, "://bad url")
	if got, _ := pf(req); got != nil {
		t.Error("非法地址时代理不应生效")
	}
}

func TestIsLocalTarget(t *testing.T) {
	cases := map[string]bool{
		"http://127.0.0.1:8080/v1":    true,
		"http://[::1]:8080/v1":        true,
		"http://localhost:11434/v1":   true,
		"http://10.1.2.3/x":           true,
		"http://192.168.0.5/x":        true,
		"http://172.20.1.1/x":         true,
		"http://169.254.10.10/x":      true,
		"http://[fd00::1]/x":          true,
		"https://api.openai.com/v1":   false,
		"https://8.8.8.8/x":           false,
		"https://example.com/x":       false,
		"https://hf-mirror.com/foo":   false,
	}
	for raw, want := range cases {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatalf("parse %s: %v", raw, err)
		}
		if got := isLocalTarget(u); got != want {
			t.Errorf("%s: got %v want %v", raw, got, want)
		}
	}
}

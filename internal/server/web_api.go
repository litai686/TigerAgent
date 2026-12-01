package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const skillStoreURL = "https://adm.tuduoduo.top/skills.json"

// handleGetSkillStore proxies the remote skill catalogue. The browser cannot
// fetch it directly because the store does not send CORS headers.
func (c *controllerV1) handleGetSkillStore(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, skillStoreURL, nil)
	if err != nil {
		jsonError(w, http.StatusBadGateway, "加载技能商店失败: "+err.Error())
		return
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		jsonError(w, http.StatusBadGateway, "加载技能商店失败: "+err.Error())
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		jsonError(w, http.StatusBadGateway, fmt.Sprintf("加载技能商店失败，服务器返回: %d", resp.StatusCode))
		return
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		jsonError(w, http.StatusBadGateway, "读取技能商店失败: "+err.Error())
		return
	}
	var items []json.RawMessage
	if err := json.Unmarshal(body, &items); err != nil {
		jsonError(w, http.StatusBadGateway, "解析技能商店数据失败: "+err.Error())
		return
	}
	jsonEncode(w, items)
}

type probeModelsRequest struct {
	BaseURL string `json:"base_url"`
	APIKey  string `json:"api_key"`
}

// handlePostProbeModels asks an OpenAI-compatible endpoint for its model list.
// The request goes through the server because browsers are subject to CORS and
// the desktop used to do the same call in Rust.
func (c *controllerV1) handlePostProbeModels(w http.ResponseWriter, r *http.Request) {
	var req probeModelsRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10)).Decode(&req); err != nil {
		jsonError(w, http.StatusBadRequest, "请求格式无效")
		return
	}
	base := strings.TrimRight(strings.TrimSpace(req.BaseURL), "/")
	if base == "" {
		jsonError(w, http.StatusBadRequest, "API 地址为空")
		return
	}
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		jsonError(w, http.StatusBadRequest, "仅支持 http/https")
		return
	}
	endpoint := base + "/models"

	client := &http.Client{
		Timeout: 10 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 3 {
				return errors.New("too many redirects")
			}
			return nil
		},
	}
	httpReq, err := http.NewRequestWithContext(r.Context(), http.MethodGet, endpoint, nil)
	if err != nil {
		jsonError(w, http.StatusBadRequest, "API 地址无效")
		return
	}
	if key := strings.TrimSpace(req.APIKey); key != "" {
		httpReq.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || isTimeout(err) {
			jsonError(w, http.StatusGatewayTimeout, "探测超时")
			return
		}
		jsonError(w, http.StatusBadGateway, fmt.Sprintf("请求 %s 失败: %v", endpoint, err))
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		jsonError(w, http.StatusBadGateway, fmt.Sprintf("%s 返回 HTTP %d", endpoint, resp.StatusCode))
		return
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		jsonError(w, http.StatusBadGateway, "读取模型列表失败: "+err.Error())
		return
	}
	ids, err := parseModelIDs(body)
	if err != nil {
		jsonError(w, http.StatusBadGateway, err.Error())
		return
	}
	jsonEncode(w, map[string]any{"models": ids})
}

func isTimeout(err error) bool {
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

func parseModelIDs(body []byte) ([]string, error) {
	var raw any
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("解析响应失败: %w", err)
	}
	items, ok := raw.([]any)
	if !ok {
		obj, objOK := raw.(map[string]any)
		if !objOK {
			return nil, errors.New("响应不是 OpenAI 兼容的模型列表")
		}
		items, ok = obj["data"].([]any)
		if !ok {
			return nil, errors.New("响应不是 OpenAI 兼容的模型列表")
		}
	}
	ids := make([]string, 0, len(items))
	for _, item := range items {
		switch v := item.(type) {
		case string:
			if v != "" {
				ids = append(ids, v)
			}
		case map[string]any:
			if id, _ := v["id"].(string); id != "" {
				ids = append(ids, id)
			}
		}
	}
	return ids, nil
}

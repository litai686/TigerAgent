// Package vision implements server-side image recognition: reading an image
// file, downscaling it, and sending it to a configured multimodal model to
// obtain a concise text description. It is the "vision bridge" that lets a
// text-only main model "see" image attachments; the agent loop calls Describe
// directly at attachment ingest time (no subcommand involved).
package vision

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"image"
	"image/gif"
	"image/jpeg"
	"image/png"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/tigerAgent/tigerAgent/internal/config"
	"github.com/tigerAgent/tigerAgent/internal/llm"

	// 注册图片解码器：标准库 png/jpeg/gif + x/image 的 webp/bmp
	_ "golang.org/x/image/bmp"
	xdraw "golang.org/x/image/draw"
	_ "golang.org/x/image/webp"
)

// 常量限制
const (
	// MaxImageBytes 单图上限（20MB，与 read_attachment_file 上限一致）。
	MaxImageBytes = 20 * 1024 * 1024
	// maxEdge 降采样后最大边长（防小上下文多模态模型超限并提速）。
	maxEdge = 2048
	// maxOutputBytes 描述文本输出上限（防超过 bash 工具 stdout 上限）。
	maxOutputBytes = 32 * 1024
	// requestTimeout B 模型单次调用超时。
	requestTimeout = 120 * time.Second
	// backendPoolWait config.Load 后等待一次远程刷新（短超时，失败用 fallback 池）。
	backendPoolWait = 2 * time.Second
)

// ErrNotImage 表示文件不是受支持的图片。
var ErrNotImage = errors.New("not an image")

// ErrImageTooLarge 表示图片超过大小上限。
var ErrImageTooLarge = errors.New("image too large")

// 固定 prompt 模板（B 模型）：只输出简洁纯文本描述，不加 markdown/对话/反问。
const (
	systemPrompt = "只输出简洁纯文本图片描述，不加 markdown/对话/反问。"
	userTemplate = "[提示: %s]\n描述图片内容"
)

// supportedMimes 受支持的图片 MIME（嗅探结果白名单）。
var supportedMimes = map[string]bool{
	"image/png":  true,
	"image/jpeg": true,
	"image/gif":  true,
	"image/webp": true,
	"image/bmp":  true,
}

// Describe 读取并降采样图片，调用配置的多模态模型，返回文本描述。
// cfg 可为 nil：此时使用内置 tigerAgent/adm-models（图片后端池随机选择一个）。
func Describe(ctx context.Context, cfg *config.ConfigStore, imagePath, hint string) (string, error) {
	if hint == "" {
		hint = "无"
	}
	// 1) 读文件 + 大小限制
	info, err := os.Stat(imagePath)
	if err != nil {
		return "", fmt.Errorf("无法访问文件: %w", err)
	}
	if info.Size() > MaxImageBytes {
		return "", fmt.Errorf("%w: 图片 '%s' 超过 20MB 上限", ErrImageTooLarge, imagePath)
	}
	data, err := os.ReadFile(imagePath)
	if err != nil {
		return "", fmt.Errorf("读取图片失败: %w", err)
	}

	// 2) MIME 嗅探
	mime := http.DetectContentType(data)
	if !supportedMimes[mime] {
		return "", fmt.Errorf("%w: vision 仅支持图片（PNG/JPEG/GIF/WebP/BMP），'%s' 不是图片", ErrNotImage, imagePath)
	}

	// 3) 解码 + 降采样（最大边 ≤ 2048px）→ 重新编码
	imgData, encMime, err := downscale(data, mime)
	if err != nil {
		return "", err
	}

	// 4) base64 data URI
	dataURI := "data:" + encMime + ";base64," + base64.StdEncoding.EncodeToString(imgData)

	// 5) 解析模型（agent_vision_model，缺省内置 tigerAgent/adm-models）
	baseURL, apiKey, modelID, err := resolveModel(ctx, cfg)
	if err != nil {
		return "", err
	}

	// 6) 调用 B 模型
	client := llm.New(baseURL, apiKey, llm.WithTimeout(requestTimeout))
	req := &llm.Request{
		Model: modelID,
		Messages: []llm.Message{
			{Role: llm.RoleSystem, RawText: systemPrompt},
			{Role: llm.RoleUser, Content: []llm.ContentPart{
				{Type: llm.PartText, Text: fmt.Sprintf(userTemplate, hint)},
				{Type: llm.PartImage, ImageURL: dataURI},
			}},
		},
	}
	var out strings.Builder
	err = client.Stream(ctx, req, llm.Handlers{
		TextDelta: func(_ string, text string) error {
			out.WriteString(text)
			return nil
		},
	})
	if err != nil {
		return "", classifyCallError(err)
	}

	text := strings.TrimSpace(out.String())
	// 7) 主动截断到 32KB，保证不超过 bash 工具 stdout 上限
	if len(text) > maxOutputBytes {
		text = text[:maxOutputBytes] + "\n...[内容截断]"
	}
	if text == "" {
		return "", fmt.Errorf("多模态模型未返回描述内容")
	}
	return text, nil
}

// downscale 解码图片，若最大边超过 maxEdge 则等比降采样（双线性插值），再按原格式
// 重新编码。GIF 取首帧；WebP/BMP 解码走 x/image，无标准库编码器则统一转 PNG。
func downscale(data []byte, mime string) ([]byte, string, error) {
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, "", fmt.Errorf("图片解码失败: %w", err)
	}
	bounds := img.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	if w <= 0 || h <= 0 {
		return nil, "", fmt.Errorf("图片尺寸无效: %dx%d", w, h)
	}
	// 等比缩放
	scale := 1.0
	if w > maxEdge || h > maxEdge {
		scale = float64(maxEdge) / float64(max(w, h))
	}
	tw, th := int(float64(w)*scale), int(float64(h)*scale)
	if tw < 1 {
		tw = 1
	}
	if th < 1 {
		th = 1
	}
	scaled := img
	if tw != w || th != h {
		scaled = resizeImage(img, tw, th)
	}

	var buf bytes.Buffer
	encMime := mime
	switch mime {
	case "image/png":
		err = png.Encode(&buf, scaled)
		encMime = "image/png"
	case "image/gif":
		err = gif.Encode(&buf, scaled, nil)
		encMime = "image/gif"
	case "image/webp", "image/bmp":
		// 无标准库编码器：统一转 PNG（解码器来自 x/image，编码走标准库）
		err = png.Encode(&buf, scaled)
		encMime = "image/png"
	default: // image/jpeg
		err = jpeg.Encode(&buf, scaled, &jpeg.Options{Quality: 85})
		encMime = "image/jpeg"
	}
	if err != nil {
		return nil, "", fmt.Errorf("图片编码失败: %w", err)
	}
	return buf.Bytes(), encMime, nil
}

// resizeImage 用双线性插值把 img 缩放到 tw x th（x/image/draw，项目已有该间接依赖）。
func resizeImage(img image.Image, tw, th int) image.Image {
	dst := image.NewRGBA(image.Rect(0, 0, tw, th))
	xdraw.BiLinear.Scale(dst, dst.Bounds(), img, img.Bounds(), xdraw.Over, nil)
	return dst
}

// DownscaleImage 解码图片，若最大边超过 maxEdge 则等比降采样（双线性插值），再按原格式
// 重新编码。供 view 工具读取超大图片时复用（多模态主模型直读场景），保证发给模型的
// 图片不超过 2048px、不触发小上下文模型的超限；WebP/BMP 无标准库编码器则统一转 PNG。
// 返回 (编码后字节, MIME)。
func DownscaleImage(data []byte, mime string) ([]byte, string, error) {
	return downscale(data, mime)
}

// resolveModel 解析多模态模型：
//   - 无配置或命中内置 tigerAgent 模型（adm-models）→ 后端池 pick(true) 取一个图片后端；
//   - 命中本地配置 provider → 普通 client（base_url/api_key 走 cfg.Resolve 模板解析）。
//
// 返回 (baseURL, apiKey, modelID)。
func resolveModel(ctx context.Context, cfg *config.ConfigStore) (string, string, string, error) {
	provider, model := "", ""
	if cfg != nil {
		if vm := cfg.Config().AgentVisionModel; vm != nil {
			provider, model = vm.Provider, vm.Model
		}
	}
	// 内置 provider tigerAgent 全部由后端池服务（模型名 adm-models），因此只要
	// provider 命中就直接从图片后端池取一个后端；旧配置里的 admImage-model
	// 也因此继续可用。
	isBuiltin := provider == "" || provider == "tigerAgent"
	if isBuiltin {
		backend, ok := config.PickImageBackend(ctx, backendPoolWait)
		if !ok {
			return "", "", "", fmt.Errorf(
				"多模态模型不可用：%s 当前无可用图片后端，请在 ADM 设置中选择多模态模型或检查后端服务", config.DisplayModelName)
		}
		return backend.BaseURL, backend.APIKey, backend.ID, nil
	}
	if cfg == nil {
		return "", "", "", fmt.Errorf("多模态模型不可用：指定了 provider '%s' 但未加载配置", provider)
	}
	pc, ok := cfg.Config().Providers.Get(provider)
	if !ok {
		return "", "", "", fmt.Errorf("多模态模型不可用：provider '%s' 未配置", provider)
	}
	apiKey, _ := cfg.Resolve(pc.APIKey)
	baseURL, _ := cfg.Resolve(pc.BaseURL)
	if baseURL == "" {
		return "", "", "", fmt.Errorf("多模态模型不可用：provider '%s' 没有 base_url", provider)
	}
	return baseURL, apiKey, model, nil
}

// classifyCallError 把 B 模型调用错误分类成模型可转述的文案（错误矩阵 #9）。
func classifyCallError(err error) error {
	var llmErr *llm.Error
	if errors.As(err, &llmErr) {
		switch llmErr.StatusCode {
		case 401:
			return fmt.Errorf("多模态模型认证失败（401）：请检查 API Key 配置")
		case 402, 403:
			return fmt.Errorf("多模态模型余额不足或无权访问（%d）：请检查账户状态", llmErr.StatusCode)
		case 404:
			return fmt.Errorf("多模态模型不存在（404）：请检查模型 ID 配置")
		}
		if llmErr.StatusCode >= 500 {
			return fmt.Errorf("多模态模型服务端错误（%d）：请稍后重试", llmErr.StatusCode)
		}
		if llmErr.StatusCode >= 400 {
			return fmt.Errorf("多模态模型请求被拒绝（%d）：%s", llmErr.StatusCode, llmErr.Message)
		}
	}
	if errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "timeout") {
		return fmt.Errorf("多模态模型调用超时（120s）：请稍后重试或检查网络")
	}
	if errors.Is(err, context.Canceled) {
		return fmt.Errorf("多模态模型调用已取消")
	}
	return fmt.Errorf("多模态模型调用失败: %v", err)
}

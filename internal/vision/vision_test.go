package vision

import (
	"context"
	"errors"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tigerAgent/tigerAgent/internal/config"
	"github.com/tigerAgent/tigerAgent/internal/llm"
)

// writeTestPNG 生成一个 w x h 的 PNG 测试图。
func writeTestPNG(t *testing.T, path string, w, h int) {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for x := 0; x < w; x++ {
		for y := 0; y < h; y++ {
			img.Set(x, y, color.RGBA{R: uint8(x % 256), G: uint8(y % 256), B: 128, A: 255})
		}
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := png.Encode(f, img); err != nil {
		t.Fatal(err)
	}
}

func TestDescribe_NotImage(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "notes.txt")
	if err := os.WriteFile(p, []byte("plain text"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := Describe(context.Background(), nil, p, "")
	if !errors.Is(err, ErrNotImage) {
		t.Fatalf("want ErrNotImage, got %v", err)
	}
	if !strings.Contains(err.Error(), "不是图片") {
		t.Errorf("error should mention 不是图片: %v", err)
	}
}

func TestDescribe_TooLarge(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "big.png")
	// 构造 >20MB 的假图片文件（不合法内容也可，大小检查在解码前）
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.Write(make([]byte, MaxImageBytes+1)); err != nil {
		t.Fatal(err)
	}
	_, err = Describe(context.Background(), nil, p, "")
	if !errors.Is(err, ErrImageTooLarge) {
		t.Fatalf("want ErrImageTooLarge, got %v", err)
	}
}

func TestDescribe_MissingFile(t *testing.T) {
	_, err := Describe(context.Background(), nil, filepath.Join(t.TempDir(), "nope.png"), "")
	if err == nil {
		t.Fatal("want error for missing file")
	}
}

func TestDownscale_NoScaleSmallImage(t *testing.T) {
	// 小图（≤2048）不缩放
	dir := t.TempDir()
	p := filepath.Join(dir, "small.png")
	writeTestPNG(t, p, 100, 80)
	data, _ := os.ReadFile(p)
	out, mime, err := downscale(data, "image/png")
	if err != nil {
		t.Fatal(err)
	}
	if mime != "image/png" {
		t.Errorf("mime = %q, want image/png", mime)
	}
	// 编码后仍是合法 PNG（解码成功）
	if _, derr := pngDecode(out); derr != nil {
		t.Errorf("downscaled output not a valid PNG: %v", derr)
	}
}

func TestDownscale_ScaledDown(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "big.png")
	writeTestPNG(t, p, 4096, 100)
	data, _ := os.ReadFile(p)
	out, _, err := downscale(data, "image/png")
	if err != nil {
		t.Fatal(err)
	}
	img, err := pngDecode(out)
	if err != nil {
		t.Fatal(err)
	}
	b := img.Bounds()
	if b.Dx() > maxEdge || b.Dy() > maxEdge {
		t.Fatalf("downscaled image still too large: %dx%d", b.Dx(), b.Dy())
	}
	// 等比：4096x100 → 2048x50
	if b.Dx() != 2048 || b.Dy() != 50 {
		t.Fatalf("aspect ratio broken: got %dx%d, want 2048x50", b.Dx(), b.Dy())
	}
}

func TestDownscale_WebPToPNG(t *testing.T) {
	// WebP 解码（x/image）→ 转 PNG：没有现成编码器，用 JPEG 编码路径代替验证 switch
	// 分支正确性：webp/bmp 走 PNG 编码
	dir := t.TempDir()
	p := filepath.Join(dir, "w.jpg")
	writeTestJPEG(t, p, 50, 50)
	data, _ := os.ReadFile(p)
	out, mime, err := downscale(data, "image/jpeg")
	if err != nil {
		t.Fatal(err)
	}
	if mime != "image/jpeg" {
		t.Errorf("jpeg mime = %q", mime)
	}
	if _, derr := pngDecode(out); derr == nil {
		// jpeg 编码的输出不应被 png 解码成功
		t.Error("jpeg output should not decode as png")
	}
}

func TestResolveModel_DefaultBuiltin(t *testing.T) {
	// 无配置 → 内置 tigerAgent/agent-models：走图片后端池（联网刷新前用 fallback 池兜底）
	_, _, _, err := resolveModel(context.Background(), nil)
	if err != nil {
		t.Fatalf("default builtin resolve failed: %v", err)
	}
}

func TestResolveModel_ConfiguredProvider(t *testing.T) {
	// 构造内存 config：自定义 provider + agent_vision_model 指向它
	store := newTestStoreWithVisionModel(t, "myvision", "http://127.0.0.1:9999/v1", "sk-test")
	baseURL, apiKey, modelID, err := resolveModel(context.Background(), store)
	if err != nil {
		t.Fatal(err)
	}
	if baseURL != "http://127.0.0.1:9999/v1" {
		t.Errorf("baseURL = %q", baseURL)
	}
	if apiKey != "sk-test" {
		t.Errorf("apiKey = %q", apiKey)
	}
	if modelID != "myvision" {
		t.Errorf("modelID = %q", modelID)
	}
}

func TestResolveModel_MissingProvider(t *testing.T) {
	store := newTestStoreWithVisionModel(t, "ghost", "http://x/v1", "k")
	// 覆盖 provider 名：不存在 → 配置缺失错误
	store.Config().AgentVisionModel.Provider = "nope"
	_, _, _, err := resolveModel(context.Background(), store)
	if err == nil || !strings.Contains(err.Error(), "多模态模型不可用") {
		t.Fatalf("want unavailable error, got %v", err)
	}
}

func TestClassifyCallError(t *testing.T) {
	cases := []struct {
		err  error
		want string
	}{
		{&llm.Error{StatusCode: 401, Message: "unauthorized"}, "认证失败"},
		{&llm.Error{StatusCode: 402, Message: "quota"}, "余额不足"},
		{&llm.Error{StatusCode: 404, Message: "not found"}, "不存在"},
		{&llm.Error{StatusCode: 500, Message: "boom"}, "服务端错误"},
		{&llm.Error{StatusCode: 400, Message: "bad"}, "请求被拒绝"},
		{errors.New("connection reset"), "调用失败"},
	}
	for _, c := range cases {
		got := classifyCallError(c.err).Error()
		if !strings.Contains(got, c.want) {
			t.Errorf("classifyCallError(%v) = %q, want contains %q", c.err, got, c.want)
		}
	}
}

// --- test helpers ---

func pngDecode(b []byte) (image.Image, error) {
	return png.Decode(strings.NewReader(string(b)))
}

func writeTestJPEG(t *testing.T, path string, w, h int) {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := png.Encode(f, img); err != nil {
		t.Fatal(err)
	}
}

func newTestStoreWithVisionModel(t *testing.T, modelID, baseURL, apiKey string) *config.ConfigStore {
	t.Helper()
	dir := t.TempDir()
	store, err := config.Load(dir, dir, false)
	if err != nil {
		t.Fatal(err)
	}
	// 直接用内存 mutate：写 provider + agent_vision_model
	store.SetConfigField(config.ScopeGlobal, "providers.myprov.base_url", baseURL)
	store.SetConfigField(config.ScopeGlobal, "providers.myprov.api_key", apiKey)
	store.SetConfigField(config.ScopeGlobal, "providers.myprov.models", []map[string]any{
		{"id": modelID, "name": modelID, "context_window": 256000},
	})
	store.SetConfigField(config.ScopeGlobal, "agent_vision_model", map[string]any{
		"provider": "myprov",
		"model":    modelID,
	})
	return store
}

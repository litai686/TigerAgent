package cmd

import (
	"fmt"
	"os"
	"strings"

	"github.com/admAgent/admAgent/internal/config"
	"github.com/admAgent/admAgent/internal/vision"
	"github.com/spf13/cobra"
)

// 退出码约定（错误矩阵）：0 成功 / 1 参数、文件、API 调用类错误 / 2 配置缺失类错误。
const (
	exitOK  = 0
	exitErr = 1 // 参数/文件/API 调用类错误
	exitCfg = 2 // 配置缺失类错误（多模态模型不可用）
)

var visionCmd = &cobra.Command{
	Use:   "vision <image-path> [hint]",
	Short: "Describe an image with the configured multimodal model",
	Long: `Describe an image file using the configured multimodal model (agent_vision_model).

Reads the image, downscales it to at most 2048px, sends it to the multimodal
model, and prints a concise plain-text description to stdout.

The main recognition path is handled server-side (attachment ingest calls
vision.Describe directly and injects the description into the context). This
subcommand remains as a manual debugging entry point and as the re-recognition
channel for cached history images (see message/content.go history hints).

Defaults to the built-in admImage-model (random pick across available image
backends). Override with "agent_vision_model" in admAgent.json:

  { "agent_vision_model": { "provider": "admAgent", "model": "admImage-model" } }

Exit codes: 0 success, 1 file/parameter/API errors, 2 model unavailable.`,
	Args: cobra.MinimumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		path := args[0]
		hint := ""
		if len(args) > 1 {
			hint = strings.Join(args[1:], " ")
		}

		cwd, err := ResolveCwd(cmd)
		if err != nil {
			return err
		}
		dataDir, _ := cmd.Flags().GetString("data-dir")
		debug, _ := cmd.Flags().GetBool("debug")

		// 加载配置（读 agent_vision_model；加载失败不致命，缺省用内置 admImage-model）
		cfg, cfgErr := config.Load(cwd, dataDir, debug)
		if cfgErr != nil {
			cfg = nil
		}

		text, err := vision.Describe(cmd.Context(), cfg, path, hint)
		if err != nil {
			code := exitErr
			// 配置缺失类错误（模型不可用）→ 退出码 2
			if isConfigError(err) || cfg == nil {
				code = exitCfg
			}
			// 错误文案走 stderr（模型读 stderr 转述给用户），并按约定退出码退出
			_, _ = fmt.Fprintln(os.Stderr, err.Error())
			os.Exit(code)
			return nil // unreachable
		}
		// 描述文本走 stdout（回流为 tool result，持久化进会话历史）
		_, _ = fmt.Fprintln(os.Stdout, text)
		return nil
	},
}

// isConfigError 判断错误是否为配置缺失类（多模态模型不可用 / provider 未配置）。
func isConfigError(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "多模态模型不可用") ||
		strings.Contains(msg, "未配置") ||
		strings.Contains(msg, "没有 base_url")
}

func init() {
	rootCmd.AddCommand(visionCmd)
}

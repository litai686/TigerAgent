package tools

import (
	"cmp"
	"context"
	"crypto/rand"
	_ "embed"
	"errors"
	"fmt"
	"html/template"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tigerAgent/tigerAgent/internal/filepathext"
	fantasy "github.com/tigerAgent/tigerAgent/internal/llm/agent"
	"github.com/tigerAgent/tigerAgent/internal/permission"
)

type DownloadParams struct {
	URL      string `json:"url" description:"The URL to download from"`
	FilePath string `json:"file_path" description:"The local file path where the downloaded content should be saved"`
	Timeout  int    `json:"timeout,omitempty" description:"Optional timeout in seconds (max 600)"`
}

type DownloadPermissionsParams struct {
	URL      string `json:"url"`
	FilePath string `json:"file_path"`
	Timeout  int    `json:"timeout,omitempty"`
}

const DownloadToolName = "download"

const (
	downloadDefaultTimeout = 300 * time.Second
	downloadMaxTimeout     = 600 * time.Second
)

// downloadTimeout resolves the per-call timeout budget. Unset means the
// default 5 minutes; a supplied value is capped at 10 minutes. The budget is
// enforced with a request context, not http.Client.Timeout, so the client can
// not silently cut a longer requested download short.
func downloadTimeout(seconds int) time.Duration {
	if seconds <= 0 {
		return downloadDefaultTimeout
	}
	timeout := time.Duration(seconds) * time.Second
	if timeout > downloadMaxTimeout {
		return downloadMaxTimeout
	}
	return timeout
}

func downloadHTTPClient(client *http.Client) *http.Client {
	if client != nil {
		return client
	}
	return &http.Client{Transport: SharedHTTPTransport()}
}

func downloadTimeoutError(timeout time.Duration) error {
	return fmt.Errorf("download timed out after %s", timeout)
}

// createDownloadTempFile creates a unique sibling file with the permissions
// os.Create would have used: 0666 filtered by umask for a new file, or the
// existing destination's mode when overwriting. os.CreateTemp hardcodes 0600
// and the later rename would replace the destination with owner-only access.
func createDownloadTempFile(dir, base string, perm os.FileMode) (*os.File, error) {
	for i := 0; i < 100; i++ {
		var suffix [8]byte
		if _, err := rand.Read(suffix[:]); err != nil {
			return nil, err
		}
		name := filepath.Join(dir, fmt.Sprintf(".%s.%x.part", base, suffix))
		f, err := os.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_EXCL, perm)
		if err == nil {
			return f, nil
		}
		if !os.IsExist(err) {
			return nil, err
		}
	}
	return nil, fmt.Errorf("failed to create temporary file for %s", base)
}

//go:embed download.md.tpl
var downloadDescriptionTmpl []byte

var downloadDescriptionTpl = template.Must(
	template.New("downloadDescription").
		Parse(string(downloadDescriptionTmpl)),
)

type downloadDescriptionData struct {
	MaxDownloadTimeout int
}

func downloadDescription() string {
	return renderTemplate(downloadDescriptionTpl, downloadDescriptionData{
		MaxDownloadTimeout: 600,
	})
}

func NewDownloadTool(permissions permission.Service, workingDir string, client *http.Client) fantasy.AgentTool {
	client = downloadHTTPClient(client)
	return fantasy.NewParallelAgentTool(
		DownloadToolName,
		downloadDescription(),
		func(ctx context.Context, params DownloadParams, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
			if params.URL == "" {
				return fantasy.NewTextErrorResponse("URL parameter is required"), nil
			}

			if params.FilePath == "" {
				return fantasy.NewTextErrorResponse("file_path parameter is required"), nil
			}

			if !strings.HasPrefix(params.URL, "http://") && !strings.HasPrefix(params.URL, "https://") {
				return fantasy.NewTextErrorResponse("URL must start with http:// or https://"), nil
			}

			filePath := filepathext.SmartJoin(workingDir, params.FilePath)
			relPath, _ := filepath.Rel(workingDir, filePath)
			relPath = filepath.ToSlash(cmp.Or(relPath, filePath))

			sessionID := GetSessionFromContext(ctx)
			if sessionID == "" {
				return fantasy.ToolResponse{}, fmt.Errorf("session ID is required for downloading files")
			}

			p, err := permissions.Request(
				ctx,
				permission.CreatePermissionRequest{
					SessionID:   sessionID,
					Path:        filePath,
					ToolName:    DownloadToolName,
					Action:      "download",
					Description: fmt.Sprintf("Download file from URL: %s to %s", params.URL, filePath),
					Params:      DownloadPermissionsParams(params),
				},
			)
			if err != nil {
				return fantasy.ToolResponse{}, err
			}
			if !p {
				return NewPermissionDeniedResponse(), nil
			}

			timeout := downloadTimeout(params.Timeout)
			requestCtx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()

			req, err := http.NewRequestWithContext(requestCtx, "GET", params.URL, nil)
			if err != nil {
				return fantasy.ToolResponse{}, fmt.Errorf("failed to create request: %w", err)
			}

			req.Header.Set("User-Agent", "github.com/tigerAgent/tigerAgent/1.0")

			resp, err := client.Do(req)
			if err != nil {
				if errors.Is(requestCtx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
					return fantasy.ToolResponse{}, downloadTimeoutError(timeout)
				}
				if errors.Is(requestCtx.Err(), context.Canceled) || errors.Is(err, context.Canceled) {
					return fantasy.ToolResponse{}, errors.New("download cancelled")
				}
				return fantasy.ToolResponse{}, fmt.Errorf("failed to download from URL: %w", err)
			}
			defer resp.Body.Close()

			if resp.StatusCode != http.StatusOK {
				return fantasy.NewTextErrorResponse(fmt.Sprintf("Request failed with status code: %d", resp.StatusCode)), nil
			}

			// Create parent directories if they don't exist
			if err := os.MkdirAll(filepath.Dir(filePath), 0o755); err != nil {
				return fantasy.ToolResponse{}, fmt.Errorf("failed to create parent directories: %w", err)
			}

			// Write to a sibling temp file so a failed or interrupted download
			// never leaves a partial file at the destination (or clobbers an
			// existing file before the new bytes are complete).
			dir := filepath.Dir(filePath)
			perm := os.FileMode(0o666)
			if info, statErr := os.Stat(filePath); statErr == nil {
				perm = info.Mode().Perm()
			}
			outFile, err := createDownloadTempFile(dir, filepath.Base(filePath), perm)
			if err != nil {
				return fantasy.ToolResponse{}, fmt.Errorf("failed to create output file: %w", err)
			}
			tmpPath := outFile.Name()
			committed := false
			defer func() {
				if !committed {
					_ = outFile.Close()
					_ = os.Remove(tmpPath)
				}
			}()

			bytesWritten, err := io.Copy(outFile, resp.Body)
			if err != nil {
				if errors.Is(requestCtx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
					return fantasy.ToolResponse{}, downloadTimeoutError(timeout)
				}
				if errors.Is(requestCtx.Err(), context.Canceled) || errors.Is(err, context.Canceled) {
					return fantasy.ToolResponse{}, errors.New("download cancelled")
				}
				return fantasy.ToolResponse{}, fmt.Errorf("download interrupted while writing file: %w", err)
			}
			if resp.ContentLength >= 0 && bytesWritten != resp.ContentLength {
				return fantasy.ToolResponse{}, fmt.Errorf("download incomplete: wrote %d of %d bytes", bytesWritten, resp.ContentLength)
			}
			if err := outFile.Close(); err != nil {
				return fantasy.ToolResponse{}, fmt.Errorf("failed to close output file: %w", err)
			}
			if err := os.Rename(tmpPath, filePath); err != nil {
				return fantasy.ToolResponse{}, fmt.Errorf("failed to write file: %w", err)
			}
			committed = true

			contentType := resp.Header.Get("Content-Type")
			responseMsg := fmt.Sprintf("Successfully downloaded %d bytes to %s", bytesWritten, relPath)
			if contentType != "" {
				responseMsg += fmt.Sprintf(" (Content-Type: %s)", contentType)
			}

			return fantasy.NewTextResponse(responseMsg), nil
		},
	)
}

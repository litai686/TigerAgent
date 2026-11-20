package managed

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const managedNodeVersion = "22.14.0"

// Node 发行包下载源：官方优先，失败后回退 npmmirror（同步官方 dist 目录，
// 含 SHASUMS256.txt；校验和仍按官方值比对，镜像只影响取包路径不影响完整性）。
var nodeDistMirrors = []string{
	"https://nodejs.org/dist",
	"https://npmmirror.com/mirrors/node",
}

// SetRuntimePreference controls whether a managed runtime is preferred over
// a system runtime (system|managed).
func (m *Manager) SetRuntimePreference(pref string) {
	m.mu.Lock()
	m.preferManaged = strings.EqualFold(strings.TrimSpace(pref), "managed")
	m.mu.Unlock()
}

func (m *Manager) nodeRuntime() (RuntimeInfo, error) {
	return m.ensureNodeRuntime(context.Background(), nil)
}

func (m *Manager) ensureNodeRuntime(ctx context.Context, job *Job) (RuntimeInfo, error) {
	dir := filepath.Join(m.root, "runtime", "node", managedNodeVersion)
	bin := nodeBinary(dir)
	if _, err := os.Stat(bin); err == nil {
		m.mu.Lock()
		m.nodeBin = bin
		m.mu.Unlock()
		m.pathMu.Lock()
		m.pathCache = ""
		m.pathMu.Unlock()
		return RuntimeInfo{Kind: "node", Version: managedNodeVersion, Source: "managed", Path: bin, Compatible: true}, nil
	}

	if job != nil {
		job.setPhase("download", 10, "downloading Node "+managedNodeVersion)
	}
	tmp, err := os.MkdirTemp(filepath.Join(m.root, "tmp"), "node-"+managedNodeVersion+"-")
	if err != nil {
		return RuntimeInfo{}, err
	}
	defer os.RemoveAll(tmp)
	archive := filepath.Join(tmp, "node.archive")
	if err := m.downloadNode(ctx, archive); err != nil {
		return RuntimeInfo{}, err
	}
	if job != nil {
		job.setPhase("verify", 55, "verifying Node archive")
	}
	if err := m.verifyNodeChecksum(ctx, archive); err != nil {
		return RuntimeInfo{}, err
	}
	if job != nil {
		job.setPhase("extract", 70, "extracting Node")
	}
	extractDir := filepath.Join(tmp, "extract")
	if err := os.MkdirAll(extractDir, 0o700); err != nil {
		return RuntimeInfo{}, err
	}
	if strings.HasSuffix(archive, ".zip") {
		err = extractZip(archive, extractDir)
	} else {
		err = extractTarGz(archive, extractDir)
	}
	if err != nil {
		return RuntimeInfo{}, err
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		return RuntimeInfo{}, err
	}
	if err := replaceDir(extractDir, dir); err != nil {
		return RuntimeInfo{}, err
	}
	bin = nodeBinary(dir)
	if _, err := os.Stat(bin); err != nil {
		return RuntimeInfo{}, fmt.Errorf("node binary not found after extraction")
	}
	m.mu.Lock()
	m.nodeBin = bin
	m.mu.Unlock()
	m.pathMu.Lock()
	m.pathCache = ""
	m.pathMu.Unlock()
	return RuntimeInfo{Kind: "node", Version: managedNodeVersion, Source: "managed", Path: bin, Compatible: true}, nil
}

func nodeBinary(dir string) string {
	if runtime.GOOS == "windows" {
		return filepath.Join(dir, "node.exe")
	}
	return filepath.Join(dir, "bin", "node")
}

func nodeArchiveName(version string) string {
	arch := runtime.GOARCH
	if arch == "amd64" {
		arch = "x64"
	}
	switch runtime.GOOS {
	case "windows":
		return "node-v" + version + "-win-" + arch + ".zip"
	case "darwin":
		return "node-v" + version + "-darwin-" + arch + ".tar.gz"
	default:
		return "node-v" + version + "-linux-" + arch + ".tar.gz"
	}
}

// httpClient returns an HTTP client that routes through the configured
// AgentProxy when one is set, falling back to the standard environment
// proxy handling.
func (m *Manager) httpClient(timeout time.Duration) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	m.mu.Lock()
	proxyURL := m.proxyURL
	m.mu.Unlock()
	if proxyURL != "" {
		if u, err := url.Parse(proxyURL); err == nil {
			transport.Proxy = http.ProxyURL(u)
		}
	}
	return &http.Client{Timeout: timeout, Transport: transport}
}

func (m *Manager) downloadNode(ctx context.Context, dst string) error {
	name := nodeArchiveName(managedNodeVersion)
	var lastErr error
	for _, base := range nodeDistMirrors {
		url := base + "/v" + managedNodeVersion + "/" + name
		err := m.downloadFile(ctx, url, dst)
		if err == nil {
			return nil
		}
		lastErr = err
	}
	return lastErr
}

func (m *Manager) downloadFile(ctx context.Context, url, dst string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := m.httpClient(10 * time.Minute).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download %s: %s", url, resp.Status)
	}
	f, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = io.Copy(f, resp.Body)
	return err
}

func (m *Manager) verifyNodeChecksum(ctx context.Context, archive string) error {
	name := nodeArchiveName(managedNodeVersion)
	var body io.ReadCloser
	var lastErr error
	for _, base := range nodeDistMirrors {
		url := base + "/v" + managedNodeVersion + "/SHASUMS256.txt"
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return err
		}
		resp, err := m.httpClient(30 * time.Second).Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			lastErr = fmt.Errorf("fetch checksums: %s", resp.Status)
			continue
		}
		body = resp.Body
		break
	}
	if body == nil {
		return lastErr
	}
	defer body.Close()
	want := ""
	sc := bufio.NewScanner(body)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) == 2 && fields[1] == name {
			want = fields[0]
			break
		}
	}
	if want == "" {
		return fmt.Errorf("checksum for %s not found", name)
	}
	h := sha256.New()
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	got := hex.EncodeToString(h.Sum(nil))
	if !strings.EqualFold(got, want) {
		return fmt.Errorf("checksum mismatch for %s", name)
	}
	return nil
}

func extractZip(src, dst string) error {
	r, err := zip.OpenReader(src)
	if err != nil {
		return err
	}
	defer r.Close()
	for _, f := range r.File {
		rel := stripTopDir(f.Name)
		if rel == "" {
			continue
		}
		path := filepath.Join(dst, rel)
		if !withinDir(dst, path) {
			return fmt.Errorf("unsafe archive entry %q", f.Name)
		}
		if f.FileInfo().IsDir() {
			if err := os.MkdirAll(path, 0o700); err != nil {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return err
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		out, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, f.Mode()|0o700)
		if err != nil {
			rc.Close()
			return err
		}
		_, err = io.Copy(out, rc)
		out.Close()
		rc.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

func extractTarGz(src, dst string) error {
	f, err := os.Open(src)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		rel := stripTopDir(h.Name)
		if rel == "" {
			continue
		}
		path := filepath.Join(dst, rel)
		if !withinDir(dst, path) {
			return fmt.Errorf("unsafe archive entry %q", h.Name)
		}
		if h.FileInfo().IsDir() {
			if err := os.MkdirAll(path, 0o700); err != nil {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return err
		}
		out, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, os.FileMode(h.Mode)|0o700)
		if err != nil {
			return err
		}
		_, err = io.Copy(out, tr)
		out.Close()
		if err != nil {
			return err
		}
	}
}

func stripTopDir(name string) string {
	name = strings.TrimPrefix(filepath.ToSlash(name), "./")
	parts := strings.SplitN(name, "/", 2)
	if len(parts) < 2 {
		return ""
	}
	return parts[1]
}

func withinDir(root, path string) bool {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	return path == root || strings.HasPrefix(path, root+string(os.PathSeparator))
}

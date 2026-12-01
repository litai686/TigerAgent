package server

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"fmt"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"strings"
)

//go:embed webui
var webAssetsFS embed.FS

const (
	webIndexPath = "/index.html"

	webCSP = "default-src 'self'; script-src 'self' 'unsafe-inline'; " +
		"style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:; " +
		"font-src 'self' data:; connect-src 'self'; worker-src 'self' blob:; " +
		"frame-ancestors 'none'; base-uri 'self'; form-action 'self'"
)

type webAsset struct {
	data        []byte
	etag        string
	contentType string
}

// EnableWebUI loads the browser UI compiled into the binary. It must be
// called before ListenAndServe.
func (s *Server) EnableWebUI() error {
	sub, err := fs.Sub(webAssetsFS, "webui")
	if err != nil {
		return fmt.Errorf("embedded web ui: %w", err)
	}
	assets, err := loadWebAssets(sub)
	if err != nil {
		return err
	}
	s.webAssets = assets
	return nil
}

func loadWebAssets(fsys fs.FS) (map[string]webAsset, error) {
	assets := map[string]webAsset{}
	err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		// Build metadata is not part of the served app.
		if p == "manifest.json" || p == "README.md" {
			return nil
		}
		data, err := fs.ReadFile(fsys, p)
		if err != nil {
			return err
		}
		key := "/" + path.Clean(strings.TrimPrefix(p, "./"))
		sum := sha256.Sum256(data)
		assets[key] = webAsset{
			data:        data,
			etag:        `"` + hex.EncodeToString(sum[:]) + `"`,
			contentType: webContentType(key),
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("load web ui assets: %w", err)
	}
	if _, ok := assets[webIndexPath]; !ok {
		return nil, fmt.Errorf("load web ui assets: %s missing", webIndexPath)
	}
	return assets, nil
}

func webContentType(name string) string {
	switch strings.ToLower(path.Ext(name)) {
	case ".html":
		return "text/html; charset=utf-8"
	case ".js", ".mjs":
		return "text/javascript; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".json":
		return "application/json"
	}
	if typ := mime.TypeByExtension(path.Ext(name)); typ != "" {
		return typ
	}
	return "application/octet-stream"
}

func (s *Server) setWebSecurityHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Content-Security-Policy", webCSP)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
}

func (s *Server) handleWebRoot(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, "/app/", http.StatusFound)
}

func (s *Server) handleWebAppRedirect(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, "/app/", http.StatusMovedPermanently)
}

func (s *Server) handleWebFavicon(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleWebAsset(w http.ResponseWriter, r *http.Request) {
	if len(s.webAssets) == 0 {
		http.NotFound(w, r)
		return
	}
	reqPath := path.Clean("/" + strings.TrimPrefix(r.URL.Path, "/"))
	if reqPath == "/" {
		reqPath = webIndexPath
	}
	asset, ok := s.webAssets[reqPath]
	if !ok {
		http.NotFound(w, r)
		return
	}
	s.setWebSecurityHeaders(w)
	w.Header().Set("ETag", asset.etag)
	w.Header().Set("Content-Type", asset.contentType)
	if reqPath == webIndexPath {
		w.Header().Set("Cache-Control", "no-store")
	} else {
		w.Header().Set("Cache-Control", "no-cache")
	}
	if match := r.Header.Get("If-None-Match"); match != "" && strings.Contains(match, asset.etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(asset.data)
}

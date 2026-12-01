package server

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	admlog "github.com/tigerAgent/tigerAgent/internal/log"
)

type requestIDKey struct{}

func WithRequestID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, requestIDKey{}, id)
}
func RequestID(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	id, _ := ctx.Value(requestIDKey{}).(string)
	return id
}

func (s *Server) loggingHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqID := r.Header.Get("x-adm-req-id")
		if reqID == "" || len(reqID) > 128 || strings.ContainsAny(reqID, "\r\n") {
			reqID = admlog.NewRequest()
		}
		r.Header.Set("x-adm-req-id", reqID)
		w.Header().Set("x-adm-req-id", reqID)
		r = r.WithContext(WithRequestID(r.Context(), reqID))
		start := time.Now()
		lrw := &loggingResponseWriter{ResponseWriter: w, statusCode: http.StatusOK}
		next.ServeHTTP(lrw, r)
		dur := time.Since(start)
		tr := admlog.TraceFromContext(r.Context()).With("req", reqID)
		if ws := r.PathValue("id"); ws != "" {
			tr.WS = ws
		}
		if cid := r.URL.Query().Get("client_id"); cid != "" {
			tr.Client = cid
		}
		lvl := slog.LevelInfo
		if r.Method == http.MethodGet {
			lvl = slog.LevelDebug
		}
		admlog.Emit(lvl, "http", "http.request", "HTTP request", map[string]any{
			"method": r.Method, "route": r.Pattern, "path_hash": admlog.Hash(r.URL.Path),
			"bytes": max(r.ContentLength, 0), "client": admlog.Hash(r.RemoteAddr),
		}, tr)
		admlog.Emit(lvl, "http", "http.response", "HTTP response", map[string]any{
			"status": lrw.statusCode, "dur_ms": dur.Milliseconds(), "bytes": lrw.bytes,
		}, tr)
	})
}

type loggingResponseWriter struct {
	http.ResponseWriter
	statusCode  int
	bytes       int64
	wroteHeader bool
}

func (w *loggingResponseWriter) WriteHeader(code int) {
	if w.wroteHeader {
		return
	}
	w.wroteHeader = true
	w.statusCode = code
	w.ResponseWriter.WriteHeader(code)
}
func (w *loggingResponseWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	n, err := w.ResponseWriter.Write(p)
	w.bytes += int64(n)
	return n, err
}
func (w *loggingResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w *loggingResponseWriter) Flush() {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	// Walk the wrapper chain via Unwrap instead of a direct type assertion:
	// an intermediate middleware wrapper that embeds http.ResponseWriter
	// without forwarding Flush used to make this a silent no-op, which
	// buffered SSE headers and events for hours.
	if err := http.NewResponseController(w.ResponseWriter).Flush(); err != nil {
		return
	}
}
func (w *loggingResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, fmt.Errorf("hijacking is not supported")
	}
	return h.Hijack()
}
func (w *loggingResponseWriter) ReadFrom(r io.Reader) (int64, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if rf, ok := w.ResponseWriter.(io.ReaderFrom); ok {
		n, err := rf.ReadFrom(r)
		w.bytes += n
		return n, err
	}
	n, err := io.Copy(struct{ io.Writer }{w}, r)
	return n, err
}
func (w *loggingResponseWriter) Push(target string, opts *http.PushOptions) error {
	if p, ok := w.ResponseWriter.(http.Pusher); ok {
		return p.Push(target, opts)
	}
	return http.ErrNotSupported
}

package server

import (
	"log/slog"
	"net/http"
	"runtime/debug"

	admlog "github.com/tigerAgent/tigerAgent/internal/log"
)

// recoverHandler wraps the next handler in a panic-recovery middleware.
// If a handler panics, the panic is logged with a stack trace and a 500
// JSON error is written to the client (when no response has been started
// yet). Without this, a panicking handler closes the connection silently
// and surfaces as an opaque EOF on the client side.
func (s *Server) recoverHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rrw := &recoverResponseWriter{ResponseWriter: w}
		defer func() {
			rec := recover()
			if rec == nil {
				return
			}
			// http.ErrAbortHandler is the documented way to abort a
			// handler without logging; preserve that contract.
			if rec == http.ErrAbortHandler {
				panic(rec)
			}
			admlog.Emit(slog.LevelError, "http", "http.panic", "HTTP handler panic", map[string]any{"route": r.Pattern, "stack": string(debug.Stack()), "sensitive": true}, admlog.TraceFromContext(r.Context()).With("req", RequestID(r.Context())))
			if !rrw.wroteHeader {
				jsonError(rrw, http.StatusInternalServerError, "internal server error")
			}
		}()
		next.ServeHTTP(rrw, r)
	})
}

// recoverResponseWriter tracks whether the response has been started so
// the recovery middleware knows if it can still write a 500 error.
type recoverResponseWriter struct {
	http.ResponseWriter
	wroteHeader bool
}

func (rrw *recoverResponseWriter) WriteHeader(code int) {
	rrw.wroteHeader = true
	rrw.ResponseWriter.WriteHeader(code)
}

func (rrw *recoverResponseWriter) Write(b []byte) (int, error) {
	rrw.wroteHeader = true
	return rrw.ResponseWriter.Write(b)
}

func (rrw *recoverResponseWriter) Unwrap() http.ResponseWriter {
	return rrw.ResponseWriter
}

// Flush forwards to the underlying writer so streaming handlers keep working
// through this wrapper. Without it the type assertion in
// loggingResponseWriter.Flush fails (this struct does not satisfy
// http.Flusher) and SSE headers/events stay buffered in the http server until
// its 4 KiB buffer fills, leaving EventSource clients stuck in "connecting".
func (rrw *recoverResponseWriter) Flush() {
	if f, ok := rrw.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

package router

import (
	"bytes"
	"encoding/base64"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"
)

const defaultRequestLogMaxBodyBytes int64 = 16 * 1024

// RequestLogOptions controls optional HTTP request/response logging.
// Bodies are disabled separately because they may contain prompts, uploads, or model outputs.
type RequestLogOptions struct {
	Enabled                 bool
	IncludeBody             bool
	IncludeSensitiveHeaders bool
	MaxBodyBytes            int64
}

func (o RequestLogOptions) withDefaults() RequestLogOptions {
	if o.MaxBodyBytes < 0 {
		o.MaxBodyBytes = 0
	}
	if o.MaxBodyBytes == 0 {
		o.MaxBodyBytes = defaultRequestLogMaxBodyBytes
	}
	return o
}

func (o RequestLogOptions) Wrap(next http.Handler, logger *slog.Logger) http.Handler {
	if !o.Enabled {
		return next
	}
	o = o.withDefaults()
	if logger == nil {
		logger = slog.Default()
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		var requestBody loggedBody
		var requestBodyErr string
		if o.IncludeBody {
			var err error
			requestBody, err = peekRequestBody(r, o.MaxBodyBytes)
			if err != nil {
				requestBodyErr = err.Error()
			}
		}

		rw := &loggingResponseWriter{ResponseWriter: w, body: newBodyCapture(o.MaxBodyBytes, o.IncludeBody)}
		next.ServeHTTP(rw, r)

		attrs := []any{
			"method", r.Method,
			"path", r.URL.Path,
			"query", r.URL.RawQuery,
			"status", rw.statusCode(),
			"duration_ms", time.Since(start).Milliseconds(),
			"remote_addr", r.RemoteAddr,
			"user_agent", r.UserAgent(),
			"request_content_length", r.ContentLength,
			"response_bytes", rw.bytesWritten,
		}
		if o.IncludeBody {
			attrs = append(attrs,
				"request_headers", loggedHeader(r.Header, !o.IncludeSensitiveHeaders),
				"request_body", requestBody.value,
				"request_body_encoding", requestBody.encoding,
				"request_body_truncated", requestBody.truncated,
				"response_headers", loggedHeader(rw.Header(), !o.IncludeSensitiveHeaders),
				"response_body", rw.body.logged().value,
				"response_body_encoding", rw.body.logged().encoding,
				"response_body_truncated", rw.body.logged().truncated,
			)
			if requestBodyErr != "" {
				attrs = append(attrs, "request_body_error", requestBodyErr)
			}
		}
		logger.Info("http request completed", attrs...)
	})
}

type loggingResponseWriter struct {
	http.ResponseWriter
	status       int
	bytesWritten int64
	body         *bodyCapture
}

func (w *loggingResponseWriter) WriteHeader(status int) {
	if w.status != 0 {
		return
	}
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

func (w *loggingResponseWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	w.body.write(p)
	n, err := w.ResponseWriter.Write(p)
	w.bytesWritten += int64(n)
	return n, err
}

func (w *loggingResponseWriter) Flush() {
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (w *loggingResponseWriter) statusCode() int {
	if w.status == 0 {
		return http.StatusOK
	}
	return w.status
}

type replayReadCloser struct {
	io.Reader
	closer io.Closer
}

func (r replayReadCloser) Close() error {
	return r.closer.Close()
}

type loggedBody struct {
	value     string
	encoding  string
	truncated bool
}

func peekRequestBody(r *http.Request, maxBytes int64) (loggedBody, error) {
	if r.Body == nil {
		return loggedBody{encoding: "utf8"}, nil
	}
	readLimit := maxBytes + 1
	peeked, err := io.ReadAll(io.LimitReader(r.Body, readLimit))
	truncated := int64(len(peeked)) > maxBytes
	loggedBytes := peeked
	if truncated {
		loggedBytes = peeked[:maxBytes]
	}
	r.Body = replayReadCloser{Reader: io.MultiReader(bytes.NewReader(peeked), r.Body), closer: r.Body}
	body := formatLoggedBody(loggedBytes, truncated)
	return body, err
}

type bodyCapture struct {
	enabled   bool
	limit     int64
	bytes     []byte
	total     int64
	truncated bool
}

func newBodyCapture(limit int64, enabled bool) *bodyCapture {
	return &bodyCapture{enabled: enabled, limit: limit}
}

func (b *bodyCapture) write(p []byte) {
	if b == nil || !b.enabled {
		return
	}
	b.total += int64(len(p))
	remaining := b.limit - int64(len(b.bytes))
	if remaining <= 0 {
		if len(p) > 0 {
			b.truncated = true
		}
		return
	}
	if int64(len(p)) > remaining {
		b.bytes = append(b.bytes, p[:remaining]...)
		b.truncated = true
		return
	}
	b.bytes = append(b.bytes, p...)
}

func (b *bodyCapture) logged() loggedBody {
	if b == nil || !b.enabled {
		return loggedBody{encoding: "utf8"}
	}
	return formatLoggedBody(b.bytes, b.truncated)
}

func formatLoggedBody(data []byte, truncated bool) loggedBody {
	if len(data) == 0 {
		return loggedBody{encoding: "utf8", truncated: truncated}
	}
	if utf8.Valid(data) {
		return loggedBody{value: string(data), encoding: "utf8", truncated: truncated}
	}
	return loggedBody{value: base64.StdEncoding.EncodeToString(data), encoding: "base64", truncated: truncated}
}

func loggedHeader(src http.Header, redactSensitive bool) map[string][]string {
	logged := make(map[string][]string, len(src))
	for key, values := range src {
		if redactSensitive && isSensitiveHeader(key) {
			logged[key] = []string{"[REDACTED]"}
			continue
		}
		logged[key] = append([]string(nil), values...)
	}
	return logged
}

func isSensitiveHeader(key string) bool {
	lower := strings.ToLower(key)
	if strings.Contains(lower, "api-key") || strings.Contains(lower, "apikey") || strings.Contains(lower, "api_key") {
		return true
	}
	switch lower {
	case "authorization", "proxy-authorization", "cookie", "set-cookie", "x-auth-token":
		return true
	default:
		return false
	}
}

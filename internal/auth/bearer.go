package auth

import (
	"net/http"
	"strings"

	"github.com/carlos-sarmiento/tambo-router/internal/openai"
)

// Middleware enforces one shared bearer token when token is non-empty.
type Middleware struct {
	Token string
}

func (m Middleware) Wrap(next http.Handler) http.Handler {
	if m.Token == "" {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !validBearer(r.Header.Get("Authorization"), m.Token) {
			openai.WriteError(w, http.StatusUnauthorized, "invalid_request_error", "unauthorized", "Authorization bearer token is missing or invalid", "")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func validBearer(header, token string) bool {
	const prefix = "Bearer "
	if !strings.HasPrefix(header, prefix) {
		return false
	}
	return strings.TrimSpace(strings.TrimPrefix(header, prefix)) == token
}

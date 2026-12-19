package auth

import (
	"crypto/sha256"
	"crypto/subtle"
	"net/http"
	"strings"

	"github.com/carlos-sarmiento/tambo-router/internal/openai"
)

// Middleware enforces one shared bearer token when token is non-empty.
type Middleware struct {
	Token string
}

// Wrap requires the shared bearer token on every request when a token is
// configured. An accepted request is passed on without its Authorization
// header: the token belongs to Tambo, and backends must never receive it.
// The caller's request is not modified, so outer middleware (request
// logging) still sees the header it was sent with.
func (m Middleware) Wrap(next http.Handler) http.Handler {
	if m.Token == "" {
		return next
	}
	want := sha256.Sum256([]byte(m.Token))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !m.authorized(r, want) {
			openai.WriteError(w, http.StatusUnauthorized, "invalid_request_error", "unauthorized", "Authorization bearer token is missing or invalid", "")
			return
		}
		inner := r.WithContext(r.Context())
		inner.Header = r.Header.Clone()
		inner.Header.Del("Authorization")
		next.ServeHTTP(w, inner)
	})
}

// Authorized reports whether r carries the configured bearer token. It is
// always true when no token is configured.
func (m Middleware) Authorized(r *http.Request) bool {
	if m.Token == "" {
		return true
	}
	return m.authorized(r, sha256.Sum256([]byte(m.Token)))
}

func (m Middleware) authorized(r *http.Request, want [sha256.Size]byte) bool {
	return validBearer(r.Header.Values("Authorization"), want)
}

// validBearer compares in constant time. Both sides are hashed first so the
// comparison does not reveal the token's length either. A request carrying
// more than one Authorization header is rejected rather than guessing which
// one counts.
func validBearer(headers []string, want [sha256.Size]byte) bool {
	if len(headers) != 1 {
		return false
	}
	const prefix = "Bearer "
	header := headers[0]
	if !strings.HasPrefix(header, prefix) {
		return false
	}
	got := sha256.Sum256([]byte(strings.TrimSpace(strings.TrimPrefix(header, prefix))))
	return subtle.ConstantTimeCompare(got[:], want[:]) == 1
}

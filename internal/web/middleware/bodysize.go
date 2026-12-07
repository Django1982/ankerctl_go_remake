package middleware

import "net/http"

const maxSmallBodyBytes = 1 << 20

// BodySizeLimit limits request body size for body-carrying HTTP methods.
func BodySizeLimit(maxBytes int64) func(http.Handler) http.Handler {
	if maxBytes <= 0 {
		maxBytes = 1 << 20 // 1 MiB fallback
	}

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodGet, http.MethodHead, http.MethodOptions:
				next.ServeHTTP(w, r)
				return
			}
			if isWebsocketPath(r.URL.Path) {
				next.ServeHTTP(w, r)
				return
			}
			limit := maxBytes
			// Only G-code uploads are large; everything else is small JSON or a login file.
			if r.URL.Path != "/api/files/local" {
				limit = min(maxBytes, maxSmallBodyBytes)
			}
			r.Body = http.MaxBytesReader(w, r.Body, limit)
			next.ServeHTTP(w, r)
		})
	}
}

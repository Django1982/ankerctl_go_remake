package middleware

import (
	"crypto/sha256"
	"crypto/subtle"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/django1982/ankerctl/internal/util"
)

// publicGETPaths lists everything readable without a key once one is configured.
// Reads are denied by default: new endpoints are protected unless added here.
var publicGETPaths = map[string]bool{
	"/api/health":  true,
	"/api/version": true,
	"/favicon.ico": true,
}

const lockedPage = `<!doctype html><meta charset="utf-8"><title>ankerctl</title>
<p>This server requires an API key. Open <code>/?apikey=YOUR_KEY</code> once to sign in.</p>
`

var setupPaths = map[string]bool{
	"/api/ankerctl/config/upload": true,
	"/api/ankerctl/config/login":  true,
}

// AuthState provides server runtime state required by auth middleware.
type AuthState interface {
	APIKey() string
	IsLoggedIn() bool
	SessionManager() *SessionManager
}

// Auth enforces API key and session-based auth with Python-compatible rules.
func Auth(state AuthState) func(http.Handler) http.Handler {
	failures := newKeyThrottle()
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			apiKey := state.APIKey()
			// Checked before any auth shortcut: it also protects installs without a key.
			if (!isPublicMethod(r.Method) || isWebSocketUpgrade(r)) &&
				(apiKey == "" || !secureEquals(r.Header.Get("X-Api-Key"), apiKey)) &&
				!isSameOrigin(r) {
				writeJSONError(w, http.StatusForbidden, "Cross-origin request refused")
				return
			}
			headerKey, queryKey := r.Header.Get("X-Api-Key"), r.URL.Query().Get("apikey")
			// An <img> on a foreign page can issue this GET, so ask where it came from.
			if r.URL.Path == reloadPath && isForeignReload(state, r, apiKey) {
				writeJSONError(w, http.StatusForbidden, "Cross-origin request refused")
				return
			}
			// A snapshot GET switches the light on and writes to disk.
			if r.URL.Path == "/api/snapshot" && headerKey == "" && queryKey == "" && isForeignSubresource(r) {
				writeJSONError(w, http.StatusForbidden, "Cross-origin request refused")
				return
			}
			if apiKey == "" {
				if !isTrustedHost(r.Host) {
					writeJSONError(w, http.StatusForbidden, "Unknown host name. Set an API key or list it in ANKERCTL_ALLOWED_HOSTS.")
					return
				}
				next.ServeHTTP(w, r)
				return
			}

			if strings.HasPrefix(r.URL.Path, "/static/") {
				next.ServeHTTP(w, r)
				return
			}

			if r.URL.Path == "/video" && secureEquals(r.Header.Get(util.InternalTokenHeader), util.InternalToken()) {
				next.ServeHTTP(w, r)
				return
			}

			if headerKey != "" || queryKey != "" {
				client := throttleClient(r)
				if client != "" && failures.locked(client) {
					writeJSONError(w, http.StatusTooManyRequests, "Too many wrong API keys")
					return
				}
				if !secureEquals(headerKey, apiKey) && !secureEquals(queryKey, apiKey) {
					if client != "" {
						failures.add(client)
					}
				}
			}

			if keyFromQuery := queryKey; keyFromQuery != "" {
				if secureEquals(keyFromQuery, apiKey) {
					// Only the page turns a URL key into a browser session. API and
					// stream clients (ffmpeg, Home Assistant, WebSockets) are served
					// directly: they keep no cookie to survive a redirect.
					if r.URL.Path != "/" {
						next.ServeHTTP(w, r)
						return
					}
					sm := state.SessionManager()
					if sm != nil {
						sm.SetAuthenticated(w, r, true)
					}
					http.Redirect(w, r, stripAPIKeyParam(r.URL), http.StatusFound)
					return
				}
			}

			if secureEquals(r.Header.Get("X-Api-Key"), apiKey) {
				next.ServeHTTP(w, r)
				return
			}

			if isPublicMethod(r.Method) && publicGETPaths[r.URL.Path] {
				next.ServeHTTP(w, r)
				return
			}

			if setupPaths[r.URL.Path] && !state.IsLoggedIn() {
				next.ServeHTTP(w, r)
				return
			}

			sm := state.SessionManager()
			if sm != nil && sm.IsAuthenticated(r) {
				next.ServeHTTP(w, r)
				return
			}

			if r.URL.Path == "/" && isPublicMethod(r.Method) {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(lockedPage))
				return
			}

			writeJSONError(w, http.StatusUnauthorized, "Unauthorized. Provide API key via X-Api-Key header or ?apikey=...")
		})
	}
}

func isPublicMethod(method string) bool {
	return method == http.MethodGet || method == http.MethodHead || method == http.MethodOptions
}

func stripAPIKeyParam(u *url.URL) string {
	copyURL := *u
	q := copyURL.Query()
	q.Del("apikey")
	copyURL.RawQuery = q.Encode()
	if copyURL.RawQuery == "" {
		return copyURL.Path
	}
	return copyURL.Path + "?" + copyURL.RawQuery
}

// isWebSocketUpgrade reports whether the request is a WebSocket upgrade.
func isWebSocketUpgrade(r *http.Request) bool {
	return strings.EqualFold(r.Header.Get("Upgrade"), "websocket")
}

// isSameOrigin rejects requests a browser sends on behalf of another origin.
// Non-browser clients (slicers, curl) send neither header and pass.
func isSameOrigin(r *http.Request) bool {
	if origin := r.Header.Get("Origin"); origin != "" {
		u, err := url.Parse(origin)
		return err == nil && strings.EqualFold(u.Host, r.Host)
	}
	site := r.Header.Get("Sec-Fetch-Site")
	return site != "same-site" && site != "cross-site"
}

const reloadPath = "/api/ankerctl/server/reload"

// isForeignReload reports a reload that would be accepted (no key configured, or
// a session cookie) but did not come from ankerctl's own pages. Requests that
// carry the key are explicit; requests without any credential get the usual 401.
func isForeignReload(state AuthState, r *http.Request, apiKey string) bool {
	if apiKey != "" {
		if secureEquals(r.Header.Get("X-Api-Key"), apiKey) || secureEquals(r.URL.Query().Get("apikey"), apiKey) {
			return false
		}
		if sm := state.SessionManager(); sm == nil || !sm.IsAuthenticated(r) {
			return false
		}
	}
	return !hasOwnReferer(r)
}

func hasOwnReferer(r *http.Request) bool {
	u, err := url.Parse(r.Referer())
	return err == nil && u.Host != "" && strings.EqualFold(u.Host, r.Host)
}

const (
	maxKeyFailures = 10
	keyFailWindow  = 5 * time.Minute
)

// keyThrottle counts wrong API keys per client. Browser sessions send no key
// and are never locked out.
type keyThrottle struct {
	mu      sync.Mutex
	entries map[string]ipEntry
}

func newKeyThrottle() *keyThrottle { return &keyThrottle{entries: map[string]ipEntry{}} }

func (t *keyThrottle) locked(client string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	e, ok := t.entries[client]
	if ok && time.Since(e.windowStart) >= keyFailWindow {
		delete(t.entries, client)
		return false
	}
	return e.count >= maxKeyFailures
}

func (t *keyThrottle) add(client string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for k, v := range t.entries {
		if time.Since(v.windowStart) >= keyFailWindow {
			delete(t.entries, k)
		}
	}
	e, ok := t.entries[client]
	if !ok {
		e.windowStart = time.Now()
	}
	e.count++
	t.entries[client] = e
}

// throttleClient names the peer a lockout applies to, or "" when clients cannot
// be told apart (a local proxy that is not trusted). Behind a trusted proxy the
// last X-Forwarded-For entry is the one the proxy itself added.
func throttleClient(r *http.Request) string {
	xff := r.Header.Get("X-Forwarded-For")
	if trustProxyEnabled() && xff != "" {
		parts := strings.Split(xff, ",")
		return strings.TrimSpace(parts[len(parts)-1])
	}
	peer := remoteIP(r)
	if ip := net.ParseIP(peer); xff != "" && ip != nil && ip.IsLoopback() {
		return ""
	}
	return peer
}

func isForeignSubresource(r *http.Request) bool {
	if site := r.Header.Get("Sec-Fetch-Site"); site == "same-site" || site == "cross-site" {
		return true
	}
	return r.Referer() != "" && !hasOwnReferer(r)
}

func secureEquals(a, b string) bool {
	// Hash both strings with SHA-256 to ensure they have the same length (32 bytes).
	// This prevents subtle.ConstantTimeCompare from leaking the length of the string via timing,
	// because it returns immediately if lengths differ.
	hashA := sha256.Sum256([]byte(a))
	hashB := sha256.Sum256([]byte(b))
	return subtle.ConstantTimeCompare(hashA[:], hashB[:]) == 1
}

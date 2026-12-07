package middleware

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/django1982/ankerctl/internal/util"
)

const guardKey = "0123456789abcdef"

func serveGuard(h http.Handler, method, path, remote string, headers map[string]string) int {
	r := httptest.NewRequest(method, path, nil)
	if strings.HasPrefix(path, "/") {
		r.Host = "localhost"
	}
	if remote != "" {
		r.RemoteAddr = remote
	}
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w.Code
}

func okAuth(key string) http.Handler {
	return Auth(hardeningState{key})(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
}

func TestAuth_InternalTokenOpensVideoOnly(t *testing.T) {
	h := okAuth(guardKey)
	hdr := map[string]string{util.InternalTokenHeader: util.InternalToken()}
	if got := serveGuard(h, "GET", "/video", "", hdr); got != 200 {
		t.Errorf("/video = %d, want 200", got)
	}
	if got := serveGuard(h, "GET", "/api/history", "", hdr); got != 401 {
		t.Errorf("/api/history = %d, want 401", got)
	}
}

func TestAuth_ReloadNeedsSameOriginReferer(t *testing.T) {
	h := okAuth("")
	const path = "/api/ankerctl/server/reload"
	for name, tc := range map[string]struct {
		referer string
		want    int
	}{
		"image on a foreign page": {"http://evil.test/page", 403},
		"no referer":              {"", 403},
		"own page":                {"http://localhost/", 200},
	} {
		if got := serveGuard(h, "GET", path, "", map[string]string{"Referer": tc.referer}); got != tc.want {
			t.Errorf("%s: status = %d, want %d", name, got, tc.want)
		}
	}
}

func TestAuth_ThrottlesKeyGuessing(t *testing.T) {
	h := okAuth(guardKey)
	wrong := map[string]string{"X-Api-Key": "wrong"}
	right := map[string]string{"X-Api-Key": guardKey}
	for range maxKeyFailures {
		serveGuard(h, "GET", "/api/history", "198.51.100.7:1000", wrong)
	}
	if got := serveGuard(h, "GET", "/api/history", "198.51.100.7:1001", right); got != 429 {
		t.Errorf("locked client = %d, want 429", got)
	}
	if got := serveGuard(h, "GET", "/api/history", "198.51.100.8:1000", right); got != 200 {
		t.Errorf("other client = %d, want 200", got)
	}
}

func TestBodySizeLimit_OnlyUploadsMayBeLarge(t *testing.T) {
	h := BodySizeLimit(8 << 20)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.ReadAll(r.Body); err != nil {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
		}
	}))
	body := strings.Repeat("x", 2<<20)
	for path, want := range map[string]int{"/api/files/local": 200, "/api/ankerctl/config/upload": 413} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)))
		if w.Code != want {
			t.Errorf("%s = %d, want %d", path, w.Code, want)
		}
	}
}

package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

type hardeningState struct{ key string }

func (s hardeningState) APIKey() string                  { return s.key }
func (s hardeningState) IsLoggedIn() bool                { return true }
func (s hardeningState) SessionManager() *SessionManager { return nil }

func TestAuthHardening(t *testing.T) {
	const key = "0123456789abcdef"
	tests := []struct {
		name, key, method, path string
		headers                 map[string]string
		want                    int
	}{
		{"unlisted read denied", key, "GET", "/api/files/printer", nil, 401},
		{"alerts denied", key, "GET", "/api/printer/alerts", nil, 401},
		{"video stream denied", key, "GET", "/video", nil, 401},
		{"root locked", key, "GET", "/", nil, 401},
		{"health public", key, "GET", "/api/health", nil, 200},
		{"version public", key, "GET", "/api/version", nil, 200},
		{"url key serves stream without redirect", key, "GET", "/video?apikey=" + key, nil, 200},
		{"url key on page redirects", key, "GET", "/?apikey=" + key, nil, 302},
		{"foreign websocket, no key set", "", "GET", "/ws/ctrl", map[string]string{"Upgrade": "websocket", "Origin": "http://evil.test"}, 403},
		{"foreign post, no key set", "", "POST", "/api/printer/gcode", map[string]string{"Origin": "http://evil.test"}, 403},
		{"same-site post without origin", "", "POST", "/api/printer/gcode", map[string]string{"Sec-Fetch-Site": "same-site"}, 403},
		{"same origin post", "", "POST", "/api/printer/gcode", map[string]string{"Origin": "http://localhost"}, 200},
		{"slicer upload", key, "POST", "/api/files/local", map[string]string{"X-Api-Key": key}, 200},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := Auth(hardeningState{tt.key})(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
			req := httptest.NewRequest(tt.method, tt.path, nil)
			req.Host = "localhost"
			for k, v := range tt.headers {
				req.Header.Set(k, v)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tt.want {
				t.Errorf("status = %d, want %d", rec.Code, tt.want)
			}
		})
	}
}

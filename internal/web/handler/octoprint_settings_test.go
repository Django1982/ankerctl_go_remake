package handler

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func TestOctoFileLocation(t *testing.T) {
	r := httptest.NewRequest("POST", "http://127.0.0.1:4470/api/files/local", nil)
	if got := octoFileLocation(r, "my pan.gcode"); got != "http://127.0.0.1:4470/api/files/local/my%20pan.gcode" {
		t.Fatal(got)
	}
}

func TestOctoSettings(t *testing.T) {
	w := httptest.NewRecorder()
	(&Handler{}).OctoSettings(w, httptest.NewRequest("GET", "/api/settings", nil))
	if w.Code != 200 {
		t.Fatal(w.Code)
	}
}

func TestOctoJobAction(t *testing.T) {
	for _, tt := range []struct {
		state, command, action, want string
		known                        bool
	}{
		{"Printing", "pause", "", "pause", true},
		{"Paused", "pause", "", "resume", true},
		{"Printing", "pause", "toggle", "pause", true},
		{"Printing", "pause", "resume", "", true},
		{"Paused", "pause", "pause", "", true},
		{"Paused", "pause", "resume", "resume", true},
		{"Printing", "cancel", "", "cancel", true},
		{"Paused", "cancel", "", "cancel", true},
		{"Operational", "pause", "", "", true},
		{"Operational", "cancel", "", "", true},
		{"Offline", "cancel", "", "", true},
		{"Operational", "start", "", "", true},
		{"Printing", "pause", "bogus", "", false},
		{"Printing", "bogus", "", "", false},
	} {
		if got, known := octoJobAction(tt.state, tt.command, tt.action); got != tt.want || known != tt.known {
			t.Errorf("%+v: got %q, %v", tt, got, known)
		}
	}
}

func TestOctoJobCommandErrors(t *testing.T) {
	for body, want := range map[string]int{
		`{"command": "cancel"}`: 409, `{"command": "bogus"}`: 400, `not json`: 400,
	} {
		w := httptest.NewRecorder()
		(&Handler{}).OctoJobCommand(w, httptest.NewRequest("POST", "/api/job", strings.NewReader(body)))
		if w.Code != want {
			t.Errorf("%s: status %d, want %d", body, w.Code, want)
		}
	}
}

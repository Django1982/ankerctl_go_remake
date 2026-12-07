package handler

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestOctoPayloads(t *testing.T) {
	printing := map[string]any{
		"state": 1, "is_printing": true, "last_filename": "cube.gcode",
		"print_progress": 40, "time_elapsed": 60, "time_remaining": 90,
	}
	tests := []struct {
		name     string
		snapshot map[string]any
		online   bool
		state    string
		total    any
	}{
		{"printing", printing, true, "Printing", 150},
		{"paused", map[string]any{"state": 2}, true, "Paused", nil},
		{"preparing", map[string]any{"state": 8}, true, "Printing", nil},
		{"idle", map[string]any{"state": 0}, true, "Operational", nil},
		{"offline", printing, false, "Offline", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			job := octoJobPayload(tt.snapshot, tt.online)
			if job["state"] != tt.state {
				t.Errorf("state = %v, want %v", job["state"], tt.state)
			}
			if got := job["job"].(map[string]any)["estimatedPrintTime"]; got != tt.total {
				t.Errorf("total = %v, want %v", got, tt.total)
			}
		})
	}
}

func TestOctoPrinterWithoutServiceIsConflict(t *testing.T) {
	w := httptest.NewRecorder()
	(&Handler{}).OctoPrinter(w, httptest.NewRequest(http.MethodGet, "/api/printer", nil))
	if w.Code != http.StatusConflict {
		t.Errorf("status = %d, want 409", w.Code)
	}
}

func TestOctoUnknownStateIsNeverReady(t *testing.T) {
	if octoStateKnown(map[string]any{"state": -1}) {
		t.Error("state without any status message must count as unknown")
	}
	midPrint := map[string]any{"state": -1, "print_progress": 40}
	if !octoStateKnown(midPrint) || octoStateText(midPrint, true) != "Printing" {
		t.Errorf("progress without a state message = %q, want Printing", octoStateText(midPrint, true))
	}
}

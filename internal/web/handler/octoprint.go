package handler

import (
	"encoding/json"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/django1982/ankerctl/internal/service"
)

// OctoPrint-compatible /api/printer and /api/job (read only), for dashboards.

// octoOnlineTimeout: the printer answers status queries every few seconds.
const octoOnlineTimeout = time.Minute

// octoKeepalive holds one reference on the MQTT service once a dashboard has
// polled, because the service otherwise only runs while a browser tab is open.
type octoKeepalive struct {
	mu   sync.Mutex
	held bool
}

func (h *Handler) octoMqtt() (*service.MqttQueue, bool) {
	if h.svc == nil {
		return nil, false
	}
	h.octo.mu.Lock()
	defer h.octo.mu.Unlock()
	if !h.octo.held {
		if _, err := h.svc.Borrow("mqttqueue"); err != nil {
			return nil, false
		}
		h.octo.held = true
	}
	return h.mqttQueue()
}

func (h *Handler) octoStatus() (map[string]any, bool) {
	mqtt, ok := h.octoMqtt()
	if !ok || time.Since(mqtt.LastMessageTime()) >= octoOnlineTimeout {
		return map[string]any{}, false
	}
	snapshot := mqtt.SnapshotState()
	return snapshot, octoStateKnown(snapshot)
}

// OctoPrinter serves GET /api/printer.
func (h *Handler) OctoPrinter(w http.ResponseWriter, _ *http.Request) {
	snapshot, online := h.octoStatus()
	if !online {
		h.writeError(w, http.StatusConflict, "Printer is not operational")
		return
	}
	h.writeJSON(w, http.StatusOK, octoPrinterPayload(snapshot))
}

// OctoJob serves GET /api/job.
func (h *Handler) OctoJob(w http.ResponseWriter, _ *http.Request) {
	snapshot, online := h.octoStatus()
	h.writeJSON(w, http.StatusOK, octoJobPayload(snapshot, online))
}

// octoStateKnown is false after a (re)connect until the printer has said what it
// is doing, so that a busy printer is never offered as ready for a new job.
func octoStateKnown(snapshot map[string]any) bool {
	if state, ok := intFromAny(snapshot["state"]); ok && state >= 0 {
		return true
	}
	progress, ok := intFromAny(snapshot["print_progress"])
	return ok && progress > 0
}

func octoStateText(snapshot map[string]any, online bool) string {
	if !online {
		return "Offline"
	}
	if state, ok := intFromAny(snapshot["state"]); ok && state < 0 {
		return "Printing" // only progress seen so far
	}
	printState, _, _, _ := buildRuntimePrintState(snapshot)
	switch printState["print_state"] {
	case "paused":
		return "Paused"
	// Preparing counts as busy so that a dashboard does not dispatch another job.
	case "preparing", "pre_print", "printing":
		return "Printing"
	}
	return "Operational"
}

func octoPrinterPayload(snapshot map[string]any) map[string]any {
	text := octoStateText(snapshot, true)
	temps := buildRuntimeTemperature(snapshot)
	tool := func(key string) map[string]any {
		return map[string]any{"actual": temps[key], "target": temps[key+"_target"], "offset": 0}
	}
	return map[string]any{
		"temperature": map[string]any{"tool0": tool("nozzle"), "bed": tool("bed")},
		"sd":          map[string]any{"ready": false},
		"state": map[string]any{
			"text": text,
			"flags": map[string]any{
				"operational": true, "printing": text == "Printing", "paused": text == "Paused",
				"pausing": false, "cancelling": false, "sdReady": false, "error": false,
				"ready": text == "Operational", "closedOrError": false,
			},
		},
	}
}

func octoJobPayload(snapshot map[string]any, online bool) map[string]any {
	text := octoStateText(snapshot, online)
	current := map[string]any{}
	if text == "Printing" || text == "Paused" {
		current = snapshot
	}
	elapsed, remaining := current["time_elapsed"], current["time_remaining"]
	var total any
	if e, ok := elapsed.(int); ok {
		if r, ok := remaining.(int); ok {
			total = e + r
		}
	}
	name := current["last_filename"]
	return map[string]any{
		"job": map[string]any{
			"file":               map[string]any{"name": name, "path": name, "origin": "local", "size": nil, "date": nil},
			"estimatedPrintTime": total,
			"filament":           nil,
		},
		"progress": map[string]any{
			"completion": current["print_progress"], "filepos": nil,
			"printTime": elapsed, "printTimeLeft": remaining,
		},
		"state": text,
	}
}

// OctoSettings serves GET /api/settings. Slicer plugins such as Cura's use it to
// check the API key, so it only lists the features ankerctl has.
func (h *Handler) OctoSettings(w http.ResponseWriter, _ *http.Request) {
	h.writeJSON(w, http.StatusOK, map[string]any{
		"api":     map[string]any{},
		"feature": map[string]any{"sdSupport": false},
		"webcam":  map[string]any{"webcamEnabled": false, "streamUrl": "", "snapshotUrl": ""},
		"plugins": map[string]any{},
	})
}

// octoFileLocation is the resource URL that OctoPrint clients expect after an upload.
func octoFileLocation(r *http.Request, name string) string {
	return "http://" + r.Host + "/api/files/local/" + url.PathEscape(name)
}

// octoJobAction maps an OctoPrint job command to "pause", "resume" or "cancel",
// or to "" if the printer's state doesn't allow it. known is false for commands
// that OctoPrint doesn't have. Starting a job isn't supported: files are printed
// as they are uploaded.
func octoJobAction(state, command, action string) (result string, known bool) {
	switch command {
	case "cancel":
		if state == "Printing" || state == "Paused" {
			return "cancel", true
		}
		return "", true
	case "pause":
		switch action {
		case "", "toggle", "pause", "resume":
		default:
			return "", false
		}
		if state == "Printing" && action != "resume" {
			return "pause", true
		}
		if state == "Paused" && action != "pause" {
			return "resume", true
		}
		return "", true
	case "start", "restart":
		return "", true
	}
	return "", false
}

// OctoJobCommand serves POST /api/job, which Cura's pause and cancel buttons use.
func (h *Handler) OctoJobCommand(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Command string `json:"command"`
		Action  string `json:"action"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		h.writeError(w, http.StatusBadRequest, "Invalid JSON")
		return
	}
	snapshot, online := h.octoStatus()
	action, known := octoJobAction(octoStateText(snapshot, online), body.Command, body.Action)
	if !known {
		h.writeError(w, http.StatusBadRequest, "Unknown command")
		return
	}
	mqtt, ok := h.octoMqtt()
	if action == "" || !ok {
		h.writeError(w, http.StatusConflict, "Not possible in the printer's current state")
		return
	}
	var err error
	switch action {
	case "pause":
		err = mqtt.PausePrint(r.Context())
	case "resume":
		err = mqtt.ResumePrint(r.Context())
	case "cancel":
		err = mqtt.StopPrint(r.Context())
	}
	if err != nil {
		h.writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

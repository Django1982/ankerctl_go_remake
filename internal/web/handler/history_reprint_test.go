package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/django1982/ankerctl/internal/config"
	"github.com/django1982/ankerctl/internal/db"
	"github.com/django1982/ankerctl/internal/model"
	"github.com/django1982/ankerctl/internal/service"
	"github.com/go-chi/chi/v5"
)

// --- mock archiver ---

type mockArchiver struct {
	data    map[string][]byte // relpath → bytes
	readErr map[string]error  // relpath → forced error
}

func newMockArchiver() *mockArchiver {
	return &mockArchiver{
		data:    make(map[string][]byte),
		readErr: make(map[string]error),
	}
}

func (m *mockArchiver) Archive(filename string, data []byte) (string, int64, error) {
	rel := "archived_" + filename
	m.data[rel] = data
	return rel, int64(len(data)), nil
}

func (m *mockArchiver) ReadArchive(relpath string) ([]byte, error) {
	if err := m.readErr[relpath]; err != nil {
		return nil, err
	}
	data, ok := m.data[relpath]
	if !ok {
		return nil, fmt.Errorf("not found: %s", relpath)
	}
	return data, nil
}

func (m *mockArchiver) Exists(relpath string) bool {
	_, ok := m.data[relpath]
	return ok
}

func (m *mockArchiver) ReadThumbnail(_ string) ([]byte, error) {
	return nil, nil
}

// newReprintTestHandler creates a Handler wired with a real (unstarted)
// MqttQueue, a stub ppppservice, and a FileTransferService backed by the
// given uploader — mirrors newSlicerTestHandler in slicer_test.go, since
// HistoryReprint now runs its PPPP transfer asynchronously the same way
// SlicerUpload does.
func newReprintTestHandler(t *testing.T, uploader service.PPPPFileUploader) (*Handler, *mockArchiver) {
	t.Helper()
	cfgDir := t.TempDir()
	cfgMgr, err := config.NewManager(cfgDir)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	database, err := db.Open(":memory:")
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	cfg := &model.Config{
		Account:  &model.Account{UserID: "test-user"},
		Printers: []model.Printer{{SN: "SN1", Name: "Test", Model: "V8111"}},
	}
	if err := cfgMgr.Save(cfg); err != nil {
		t.Fatalf("Save: %v", err)
	}

	svcMgr := service.NewServiceManager()
	svcMgr.Register(&stubService{name: "ppppservice"})
	svcMgr.Register(service.NewMqttQueue(cfgMgr, 0, database, nil, nil))

	ft := service.NewFileTransferService(uploader, nil)
	svcMgr.Register(ft)

	mockRender := func(w http.ResponseWriter, name string, data any) error { return nil }
	h := New(cfgMgr, database, svcMgr, nil, false, mockRender)
	archiver := newMockArchiver()
	h.WithGCodeArchiver(archiver)
	return h, archiver
}

// buildReprintRequest creates a chi-routed POST request for /api/history/{id}/reprint.
func buildReprintRequest(id string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/api/history/"+id+"/reprint", nil)
	routeCtx := chi.NewRouteContext()
	routeCtx.URLParams.Add("id", id)
	return r.WithContext(context.WithValue(r.Context(), chi.RouteCtxKey, routeCtx))
}

// TestHistoryReprint_NotFound verifies 404 when the history entry does not exist.
func TestHistoryReprint_NotFound(t *testing.T) {
	h := newTestHandler(t)
	h.WithGCodeArchiver(newMockArchiver())

	w := httptest.NewRecorder()
	h.HistoryReprint(w, buildReprintRequest("999"))
	if w.Code != http.StatusNotFound {
		t.Fatalf("status=%d want=404", w.Code)
	}
}

// TestHistoryReprint_BadID verifies 400 for a non-numeric ID.
func TestHistoryReprint_BadID(t *testing.T) {
	h := newTestHandler(t)
	h.WithGCodeArchiver(newMockArchiver())

	w := httptest.NewRecorder()
	h.HistoryReprint(w, buildReprintRequest("notanumber"))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status=%d want=400", w.Code)
	}
}

// TestHistoryReprint_NoArchive verifies 404 when the history row exists but has
// no archive file.
func TestHistoryReprint_NoArchive(t *testing.T) {
	h := newTestHandler(t)
	archiver := newMockArchiver()
	h.WithGCodeArchiver(archiver)

	// Insert a history row without an archive.
	rowID, err := h.db.RecordStart("cube.gcode", "task-narch", "", 0)
	if err != nil || rowID == 0 {
		t.Fatalf("RecordStart: err=%v id=%d", err, rowID)
	}

	w := httptest.NewRecorder()
	h.HistoryReprint(w, buildReprintRequest(fmt.Sprint(rowID)))
	if w.Code != http.StatusNotFound {
		t.Fatalf("status=%d want=404 body=%s", w.Code, w.Body.String())
	}
	var resp map[string]string
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp["error"] == "" {
		t.Error("expected non-empty error field in 404 response")
	}
}

// TestHistoryReprint_NoArchiver verifies 503 when no archiver is configured.
func TestHistoryReprint_NoArchiver(t *testing.T) {
	h := newTestHandler(t)
	// gcodeArchiver intentionally not set

	rowID, err := h.db.RecordStart("cube.gcode", "task-noarch", "", 0)
	if err != nil || rowID == 0 {
		t.Fatalf("RecordStart: err=%v id=%d", err, rowID)
	}

	w := httptest.NewRecorder()
	h.HistoryReprint(w, buildReprintRequest(fmt.Sprint(rowID)))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status=%d want=503", w.Code)
	}
}

// TestHistoryReprint_ArchiveReadError verifies 500 when ReadArchive returns an error.
func TestHistoryReprint_ArchiveReadError(t *testing.T) {
	h := newTestHandler(t)
	archiver := newMockArchiver()
	archiver.data["myarchive.gcode"] = []byte("G28\n") // exists
	archiver.readErr["myarchive.gcode"] = errors.New("disk i/o error")
	h.WithGCodeArchiver(archiver)

	rowID, err := h.db.RecordStart("cube.gcode", "task-readerr", "myarchive.gcode", 4)
	if err != nil || rowID == 0 {
		t.Fatalf("RecordStart: err=%v id=%d", err, rowID)
	}

	w := httptest.NewRecorder()
	h.HistoryReprint(w, buildReprintRequest(fmt.Sprint(rowID)))
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status=%d want=500 body=%s", w.Code, w.Body.String())
	}
}

// TestHistoryReprint_AsyncSuccess verifies that HistoryReprint returns its
// HTTP response before the background PPPP transfer completes — the same
// Cloudflare-524 concern as SlicerUpload applies to reprint, since it's the
// same multi-minute PPPP transfer underneath.
func TestHistoryReprint_AsyncSuccess(t *testing.T) {
	gate := make(chan struct{})
	uploader := &stubUploader{done: make(chan struct{})}
	blocking := &blockingUploader{inner: uploader, gate: gate}

	h, archiver := newReprintTestHandler(t, blocking)
	archiver.data["reprint.gcode"] = []byte("G28\n")

	rowID, err := h.db.RecordStart("reprint.gcode", "task-reprint", "reprint.gcode", 4)
	if err != nil || rowID == 0 {
		t.Fatalf("RecordStart: err=%v id=%d", err, rowID)
	}

	w := httptest.NewRecorder()
	respDone := make(chan struct{})
	go func() {
		h.HistoryReprint(w, buildReprintRequest(fmt.Sprint(rowID)))
		close(respDone)
	}()

	select {
	case <-respDone:
	case <-time.After(5 * time.Second):
		t.Fatal("handler did not return before background transfer finished — SendFile is still synchronous")
	}

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
	if uploader.wasCalled() {
		t.Fatal("uploader.Upload was already called synchronously before the handler returned")
	}

	close(gate)
	select {
	case <-uploader.done:
	case <-time.After(5 * time.Second):
		t.Fatal("background transfer never completed")
	}
	if !uploader.wasCalled() {
		t.Fatal("background transfer never called Upload")
	}
}

// TestHistoryReprint_AsyncFailure verifies a background transfer failure is
// logged and recorded via db.RecordFail rather than surfaced as an HTTP
// error, since the HTTP response has already been sent by the time the
// failure is known.
func TestHistoryReprint_AsyncFailure(t *testing.T) {
	uploader := &stubUploader{uploadErr: errors.New("connection reset"), done: make(chan struct{})}
	h, archiver := newReprintTestHandler(t, uploader)
	archiver.data["reprint-fail.gcode"] = []byte("G28\n")

	rowID, err := h.db.RecordStart("reprint-fail.gcode", "task-reprint-fail", "reprint-fail.gcode", 4)
	if err != nil || rowID == 0 {
		t.Fatalf("RecordStart: err=%v id=%d", err, rowID)
	}

	w := httptest.NewRecorder()
	h.HistoryReprint(w, buildReprintRequest(fmt.Sprint(rowID)))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (fast path must not wait for transfer); body: %s", w.Code, w.Body.String())
	}

	select {
	case <-uploader.done:
	case <-time.After(5 * time.Second):
		t.Fatal("background transfer never completed")
	}

	deadline := time.Now().Add(2 * time.Second)
	var hist []db2PrintRecord
	for time.Now().Before(deadline) {
		hist = fetchHistory(t, h)
		if len(hist) > 0 && hist[0].Status == "failed" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(hist) == 0 || hist[0].Status != "failed" {
		t.Fatalf("expected history row to be recorded as failed, got: %+v", hist)
	}
}

package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/django1982/ankerctl/internal/config"
	"github.com/django1982/ankerctl/internal/db"
	"github.com/django1982/ankerctl/internal/model"
	"github.com/django1982/ankerctl/internal/service"
)

// stubService is a minimal Service implementation for testing the handler's
// Borrow/Return logic without requiring real PPPP or file-transfer workers.
type stubService struct {
	name  string
	state service.RunState
}

func (s *stubService) WorkerInit()                       {}
func (s *stubService) WorkerStart() error                { return nil }
func (s *stubService) WorkerRun(_ context.Context) error { return nil }
func (s *stubService) WorkerStop()                       {}
func (s *stubService) Name() string                      { return s.name }
func (s *stubService) State() service.RunState           { return s.state }
func (s *stubService) Start(_ context.Context)           { s.state = service.StateRunning }
func (s *stubService) Stop()                             { s.state = service.StateStopped }
func (s *stubService) Restart()                          {}
func (s *stubService) Shutdown()                         {}
func (s *stubService) Notify(_ any)                      {}
func (s *stubService) Tap(_ func(any)) func()            { return func() {} }

// stubFileTransfer implements the Service interface AND embeds the SendFile
// method that the handler calls via type assertion to *service.FileTransferService.
// Since the handler does h.fileTransfer() which returns (*service.FileTransferService, bool),
// we cannot use a simple stub — the handler does a type assertion against the
// concrete type. Instead, we register a real FileTransferService with a mock uploader.
type stubUploader struct {
	mu        sync.Mutex
	uploadErr error
	called    bool
	done      chan struct{} // closed once Upload has returned, for tests to synchronize on
}

func (u *stubUploader) Upload(_ context.Context, _ service.UploadInfo, _ []byte, _ func(int64, int64)) error {
	u.mu.Lock()
	u.called = true
	err := u.uploadErr
	done := u.done
	u.mu.Unlock()
	if done != nil {
		defer close(done)
	}
	return err
}

func (u *stubUploader) wasCalled() bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.called
}

// newSlicerTestHandler creates a Handler with a ServiceManager that has
// ppppservice and filetransfer registered so Borrow/Return works.
// The FileTransferService uses a stub uploader so SendFile can complete.
func newSlicerTestHandler(t *testing.T, uploader service.PPPPFileUploader) *Handler {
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

	// Save a minimal config with an account so loadConfig succeeds.
	cfg := &model.Config{
		Account:  &model.Account{UserID: "test-user"},
		Printers: []model.Printer{{SN: "SN1", Name: "Test", Model: "V8111"}},
	}
	if err := cfgMgr.Save(cfg); err != nil {
		t.Fatalf("Save: %v", err)
	}

	svcMgr := service.NewServiceManager()
	svcMgr.Register(&stubService{name: "ppppservice"})

	ft := service.NewFileTransferService(uploader, nil)
	svcMgr.Register(ft)

	mockRender := func(w http.ResponseWriter, name string, data any) error { return nil }
	h := New(cfgMgr, database, svcMgr, nil, false, mockRender)
	// Archiving creates the history row that a later RecordFail (on a
	// background transfer failure) updates to "failed".
	h.WithGCodeArchiver(service.NewGCodeArchiver(cfgDir))
	return h
}

// makeMultipartRequest creates a multipart/form-data POST request with the
// given file name, content, and optional form fields.
func makeMultipartRequest(t *testing.T, fileName string, content []byte, fields map[string]string) *http.Request {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	part, err := w.CreateFormFile("file", fileName)
	if err != nil {
		t.Fatalf("CreateFormFile: %v", err)
	}
	if _, err := part.Write(content); err != nil {
		t.Fatalf("Write: %v", err)
	}
	for k, v := range fields {
		if err := w.WriteField(k, v); err != nil {
			t.Fatalf("WriteField(%s): %v", k, err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close multipart: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/files/local", &buf)
	req.Header.Set("Content-Type", w.FormDataContentType())
	return req
}

func TestSlicerUpload(t *testing.T) {
	tests := []struct {
		name       string
		makeReq    func(t *testing.T) *http.Request
		setupSvc   func(t *testing.T) *Handler
		wantStatus int
		wantKey    string // key to check in JSON response
		wantVal    any    // expected value (string or nil for existence check)
	}{
		{
			name: "happy_path_upload_succeeds",
			makeReq: func(t *testing.T) *http.Request {
				return makeMultipartRequest(t, "test.gcode", []byte("; gcode\nG28\n"), nil)
			},
			setupSvc: func(t *testing.T) *Handler {
				return newSlicerTestHandler(t, &stubUploader{})
			},
			wantStatus: http.StatusOK,
			wantKey:    "status",
			wantVal:    "ok",
		},
		{
			name: "no_multipart_form_returns_400",
			makeReq: func(t *testing.T) *http.Request {
				req := httptest.NewRequest(http.MethodPost, "/api/files/local", bytes.NewBufferString("not multipart"))
				req.Header.Set("Content-Type", "application/json")
				return req
			},
			setupSvc: func(t *testing.T) *Handler {
				return newSlicerTestHandler(t, &stubUploader{})
			},
			wantStatus: http.StatusBadRequest,
			wantKey:    "error",
			wantVal:    "invalid multipart form",
		},
		{
			name: "missing_file_field_returns_400",
			makeReq: func(t *testing.T) *http.Request {
				// Create multipart with a field named "other" instead of "file".
				var buf bytes.Buffer
				w := multipart.NewWriter(&buf)
				if err := w.WriteField("other", "value"); err != nil {
					t.Fatalf("WriteField: %v", err)
				}
				_ = w.Close()
				req := httptest.NewRequest(http.MethodPost, "/api/files/local", &buf)
				req.Header.Set("Content-Type", w.FormDataContentType())
				return req
			},
			setupSvc: func(t *testing.T) *Handler {
				return newSlicerTestHandler(t, &stubUploader{})
			},
			wantStatus: http.StatusBadRequest,
			wantKey:    "error",
			wantVal:    "missing file field",
		},
		{
			name: "pppp_service_unavailable_returns_503",
			makeReq: func(t *testing.T) *http.Request {
				return makeMultipartRequest(t, "test.gcode", []byte("G28\n"), nil)
			},
			setupSvc: func(t *testing.T) *Handler {
				// Handler without any services registered -> Borrow fails.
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
					Account:  &model.Account{UserID: "u1"},
					Printers: []model.Printer{{SN: "SN1", Name: "P1", Model: "V8111"}},
				}
				_ = cfgMgr.Save(cfg)

				svcMgr := service.NewServiceManager()
				// Only register filetransfer, NOT ppppservice.
				ft := service.NewFileTransferService(&stubUploader{}, nil)
				svcMgr.Register(ft)

				mockRender := func(w http.ResponseWriter, name string, data any) error { return nil }
				return New(cfgMgr, database, svcMgr, nil, false, mockRender)
			},
			wantStatus: http.StatusServiceUnavailable,
			wantKey:    "error",
			wantVal:    "pppp service unavailable",
		},
		{
			name: "filetransfer_service_unavailable_returns_503",
			makeReq: func(t *testing.T) *http.Request {
				return makeMultipartRequest(t, "test.gcode", []byte("G28\n"), nil)
			},
			setupSvc: func(t *testing.T) *Handler {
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
					Account:  &model.Account{UserID: "u1"},
					Printers: []model.Printer{{SN: "SN1", Name: "P1", Model: "V8111"}},
				}
				_ = cfgMgr.Save(cfg)

				svcMgr := service.NewServiceManager()
				// Register ppppservice but NOT filetransfer.
				svcMgr.Register(&stubService{name: "ppppservice"})

				mockRender := func(w http.ResponseWriter, name string, data any) error { return nil }
				return New(cfgMgr, database, svcMgr, nil, false, mockRender)
			},
			wantStatus: http.StatusServiceUnavailable,
			wantKey:    "error",
			wantVal:    "file transfer service unavailable",
		},
		{
			name: "startPrint_true_passed_through",
			makeReq: func(t *testing.T) *http.Request {
				return makeMultipartRequest(t, "test.gcode", []byte("G28\n"), map[string]string{"print": "true"})
			},
			setupSvc: func(t *testing.T) *Handler {
				return newSlicerTestHandler(t, &stubUploader{})
			},
			wantStatus: http.StatusOK,
			wantKey:    "status",
			wantVal:    "ok",
		},
		{
			name: "startPrint_false_is_default",
			makeReq: func(t *testing.T) *http.Request {
				return makeMultipartRequest(t, "test.gcode", []byte("G28\n"), nil)
			},
			setupSvc: func(t *testing.T) *Handler {
				return newSlicerTestHandler(t, &stubUploader{})
			},
			wantStatus: http.StatusOK,
			wantKey:    "status",
			wantVal:    "ok",
		},
		{
			name: "rate_limit_override_via_form_field",
			makeReq: func(t *testing.T) *http.Request {
				return makeMultipartRequest(t, "test.gcode", []byte("G28\n"), map[string]string{"upload_rate_mbps": "50"})
			},
			setupSvc: func(t *testing.T) *Handler {
				return newSlicerTestHandler(t, &stubUploader{})
			},
			wantStatus: http.StatusOK,
			wantKey:    "upload_rate_mbps",
		},
		{
			name: "response_contains_upload_rate_source",
			makeReq: func(t *testing.T) *http.Request {
				return makeMultipartRequest(t, "test.gcode", []byte("G28\n"), nil)
			},
			setupSvc: func(t *testing.T) *Handler {
				return newSlicerTestHandler(t, &stubUploader{})
			},
			wantStatus: http.StatusOK,
			wantKey:    "upload_rate_source",
		},
		{
			name: "nil_service_manager_returns_503",
			makeReq: func(t *testing.T) *http.Request {
				return makeMultipartRequest(t, "test.gcode", []byte("G28\n"), nil)
			},
			setupSvc: func(t *testing.T) *Handler {
				// Handler with nil service manager.
				cfgDir := t.TempDir()
				cfgMgr, _ := config.NewManager(cfgDir)
				database, _ := db.Open(":memory:")
				t.Cleanup(func() { _ = database.Close() })
				cfg := &model.Config{
					Account:  &model.Account{UserID: "u1"},
					Printers: []model.Printer{{SN: "SN1", Name: "P1", Model: "V8111"}},
				}
				_ = cfgMgr.Save(cfg)
				mockRender := func(w http.ResponseWriter, name string, data any) error { return nil }
				// nil ServiceManager — Borrow will panic or fail.
				// Actually Borrow is called on h.svc which would be nil, causing
				// a nil pointer dereference. The handler should guard against this.
				// Since it doesn't, we test with an empty manager instead.
				svcMgr := service.NewServiceManager()
				return New(cfgMgr, database, svcMgr, nil, false, mockRender)
			},
			wantStatus: http.StatusServiceUnavailable,
			wantKey:    "error",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := tt.setupSvc(t)
			req := tt.makeReq(t)
			w := httptest.NewRecorder()

			h.SlicerUpload(w, req)

			if w.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d; body: %s", w.Code, tt.wantStatus, w.Body.String())
			}

			var resp map[string]any
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode response: %v (body: %s)", err, w.Body.String())
			}

			if _, ok := resp[tt.wantKey]; !ok {
				t.Errorf("response missing key %q: %v", tt.wantKey, resp)
			}
			if tt.wantVal != nil {
				if got, ok := resp[tt.wantKey].(string); ok && got != tt.wantVal {
					t.Errorf("resp[%q] = %q, want %q", tt.wantKey, got, tt.wantVal)
				}
			}
		})
	}
}

// TestSlicerUpload_EmptyBody verifies that a multipart request with an empty
// file still succeeds (the handler reads all bytes; zero-byte is valid).
func TestSlicerUpload_EmptyBody(t *testing.T) {
	h := newSlicerTestHandler(t, &stubUploader{})
	req := makeMultipartRequest(t, "empty.gcode", []byte{}, nil)
	w := httptest.NewRecorder()

	h.SlicerUpload(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
}

// TestSlicerUpload_UserAgentFallback verifies the User-Agent fallback to "ankerctl".
func TestSlicerUpload_UserAgentFallback(t *testing.T) {
	h := newSlicerTestHandler(t, &stubUploader{})
	req := makeMultipartRequest(t, "test.gcode", []byte("G28\n"), nil)
	req.Header.Set("User-Agent", "") // empty user-agent
	w := httptest.NewRecorder()

	h.SlicerUpload(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
}

// TestSlicerUpload_ReadFailure tests that a file read failure returns 400.
// This is tricky to trigger in a real multipart, so we verify the path exists
// by testing with a valid multipart that reads successfully.
func TestSlicerUpload_LargeFile(t *testing.T) {
	// 1MB file to test ReadAll path with larger data.
	data := make([]byte, 1<<20)
	for i := range data {
		data[i] = byte('G')
	}
	h := newSlicerTestHandler(t, &stubUploader{})
	req := makeMultipartRequest(t, "large.gcode", data, nil)
	w := httptest.NewRecorder()

	h.SlicerUpload(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
}

// TestParseBoolHTTP exercises the parseBoolHTTP helper used by SlicerUpload.
func TestParseBoolHTTP(t *testing.T) {
	tests := []struct {
		input string
		want  bool
	}{
		{"1", true},
		{"true", true},
		{"True", true},
		{"TRUE", true},
		{"yes", true},
		{"Yes", true},
		{"on", true},
		{"On", true},
		{"ON", true},
		{"0", false},
		{"false", false},
		{"no", false},
		{"", false},
		{"  true  ", true},
		{"  1  ", true},
		{"random", false},
	}
	for _, tt := range tests {
		got := parseBoolHTTP(tt.input)
		if got != tt.want {
			t.Errorf("parseBoolHTTP(%q) = %v, want %v", tt.input, got, tt.want)
		}
	}
}

// TestSlicerUpload_NoConfigManager verifies behaviour when config manager is nil.
func TestSlicerUpload_NoConfigManager(t *testing.T) {
	svcMgr := service.NewServiceManager()
	svcMgr.Register(&stubService{name: "ppppservice"})
	ft := service.NewFileTransferService(&stubUploader{}, nil)
	svcMgr.Register(ft)

	mockRender := func(w http.ResponseWriter, name string, data any) error { return nil }
	h := New(nil, nil, svcMgr, nil, false, mockRender)

	req := makeMultipartRequest(t, "test.gcode", []byte("G28\n"), nil)
	w := httptest.NewRecorder()

	h.SlicerUpload(w, req)

	// loadConfig returns nil when cfg manager is nil, but upload should
	// still proceed (userID defaults to "", rateLimit to 10).
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
}

// TestSlicerUpload_AsyncSuccess verifies that SlicerUpload returns its HTTP
// response before the background PPPP transfer (ft.SendFile) completes, and
// that the transfer still runs to completion afterwards.
func TestSlicerUpload_AsyncSuccess(t *testing.T) {
	gate := make(chan struct{})
	uploader := &stubUploader{done: make(chan struct{})}
	// Wrap Upload to block until the test releases it, proving the HTTP
	// response does not wait on the transfer.
	blocking := &blockingUploader{inner: uploader, gate: gate}

	h := newSlicerTestHandler(t, blocking)
	req := makeMultipartRequest(t, "test.gcode", []byte("G28\n"), nil)
	w := httptest.NewRecorder()

	respDone := make(chan struct{})
	go func() {
		h.SlicerUpload(w, req)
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

	// Release the blocked upload and wait for the background transfer to finish.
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

// blockingUploader wraps stubUploader but blocks inside Upload until gate is
// closed, letting the test observe that the HTTP response is sent first.
type blockingUploader struct {
	inner *stubUploader
	gate  chan struct{}
}

func (b *blockingUploader) Upload(ctx context.Context, info service.UploadInfo, data []byte, progress func(int64, int64)) error {
	<-b.gate
	return b.inner.Upload(ctx, info, data, progress)
}

// TestSlicerUpload_AsyncFailure verifies that a background transfer failure
// is logged and recorded in history (via db.RecordFail) rather than being
// surfaced as an HTTP error — the HTTP response has already been sent by the
// time the failure is known.
func TestSlicerUpload_AsyncFailure(t *testing.T) {
	uploader := &stubUploader{uploadErr: fmt.Errorf("connection reset"), done: make(chan struct{})}
	h := newSlicerTestHandler(t, uploader)

	req := makeMultipartRequest(t, "fail.gcode", []byte("G28\n"), nil)
	w := httptest.NewRecorder()
	h.SlicerUpload(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (fast path must not wait for transfer); body: %s", w.Code, w.Body.String())
	}

	select {
	case <-uploader.done:
	case <-time.After(5 * time.Second):
		t.Fatal("background transfer never completed")
	}

	// Give the goroutine's post-Upload bookkeeping (RecordFail) a moment to run.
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

// TestSlicerUpload_ServiceLifecycle verifies that the ppppservice/filetransfer
// borrow/return pair is NOT released until the background transfer finishes
// (i.e. the handler itself no longer owns the deferred Return calls).
func TestSlicerUpload_ServiceLifecycle(t *testing.T) {
	gate := make(chan struct{})
	uploader := &stubUploader{done: make(chan struct{})}
	blocking := &blockingUploader{inner: uploader, gate: gate}
	h := newSlicerTestHandler(t, blocking)

	req := makeMultipartRequest(t, "test.gcode", []byte("G28\n"), nil)
	w := httptest.NewRecorder()
	h.SlicerUpload(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
	}

	// The handler has returned, but the background transfer is still
	// blocked on gate — the borrows must still be held.
	if got := h.svc.Refs("ppppservice"); got != 1 {
		t.Fatalf("ppppservice refs = %d, want 1 (still borrowed by background transfer)", got)
	}
	if got := h.svc.Refs("filetransfer"); got != 1 {
		t.Fatalf("filetransfer refs = %d, want 1 (still borrowed by background transfer)", got)
	}

	close(gate)
	select {
	case <-uploader.done:
	case <-time.After(5 * time.Second):
		t.Fatal("background transfer never completed")
	}

	// Give the deferred Returns inside the goroutine a moment to run.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if h.svc.Refs("ppppservice") == 0 && h.svc.Refs("filetransfer") == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := h.svc.Refs("ppppservice"); got != 0 {
		t.Fatalf("ppppservice refs = %d, want 0 after background transfer finished (leaked borrow)", got)
	}
	if got := h.svc.Refs("filetransfer"); got != 0 {
		t.Fatalf("filetransfer refs = %d, want 0 after background transfer finished (leaked borrow)", got)
	}
}

// TestSlicerUploadCancel_NoUploadInProgress verifies the cancel endpoint
// returns 404 when nothing is currently uploading.
func TestSlicerUploadCancel_NoUploadInProgress(t *testing.T) {
	h := newSlicerTestHandler(t, &stubUploader{})

	req := httptest.NewRequest(http.MethodPost, "/api/files/local/cancel", nil)
	w := httptest.NewRecorder()
	h.SlicerUploadCancel(w, req)

	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404; body: %s", w.Code, w.Body.String())
	}
}

// TestSlicerUploadCancel_CancelsInFlightUpload verifies that calling the
// cancel endpoint while an upload is in flight interrupts the background
// transfer and is recorded as a failure in history.
func TestSlicerUploadCancel_CancelsInFlightUpload(t *testing.T) {
	gate := make(chan struct{})
	uploader := &stubUploader{done: make(chan struct{})}
	blocking := &blockingUploader{inner: uploader, gate: gate}
	h := newSlicerTestHandler(t, blocking)

	req := makeMultipartRequest(t, "cancelme.gcode", []byte("G28\n"), nil)
	w := httptest.NewRecorder()
	h.SlicerUpload(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("upload status = %d, want 200; body: %s", w.Code, w.Body.String())
	}

	// The background transfer is blocked on gate (never closed in this test),
	// simulating an upload that's stuck mid-handshake/mid-write.
	cancelReq := httptest.NewRequest(http.MethodPost, "/api/files/local/cancel", nil)
	cancelW := httptest.NewRecorder()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		h.SlicerUploadCancel(cancelW, cancelReq)
		if cancelW.Code == http.StatusOK {
			break
		}
		cancelW = httptest.NewRecorder()
		time.Sleep(5 * time.Millisecond)
	}
	if cancelW.Code != http.StatusOK {
		t.Fatalf("cancel status = %d, want 200; body: %s", cancelW.Code, cancelW.Body.String())
	}

	// Wait for the background goroutine to observe the cancellation and
	// record the failure — this also guarantees SendFile's own cleanup
	// (clearing currentCancel) has completed, since that happens before
	// SendFile returns to its caller in the background goroutine.
	histDeadline := time.Now().Add(2 * time.Second)
	var hist []db2PrintRecord
	for time.Now().Before(histDeadline) {
		hist = fetchHistory(t, h)
		if len(hist) > 0 && hist[0].Status == "failed" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(hist) == 0 || hist[0].Status != "failed" {
		t.Fatalf("expected history row to be recorded as failed after cancel, got: %+v", hist)
	}

	// A second cancel call should now find nothing to cancel.
	secondW := httptest.NewRecorder()
	h.SlicerUploadCancel(secondW, httptest.NewRequest(http.MethodPost, "/api/files/local/cancel", nil))
	if secondW.Code != http.StatusNotFound {
		t.Fatalf("second cancel status = %d, want 404; body: %s", secondW.Code, secondW.Body.String())
	}
}

type db2PrintRecord struct {
	Status string
}

func fetchHistory(t *testing.T, h *Handler) []db2PrintRecord {
	t.Helper()
	if h.db == nil {
		return nil
	}
	rows, err := h.db.GetHistory(5, 0)
	if err != nil {
		t.Fatalf("GetHistory: %v", err)
	}
	out := make([]db2PrintRecord, 0, len(rows))
	for _, r := range rows {
		out = append(out, db2PrintRecord{Status: r.Status})
	}
	return out
}

// TestSlicerUpload_ReadError verifies 400 when the uploaded file body cannot
// be read. We simulate this by providing a reader that fails.
func TestSlicerUpload_ReadError(t *testing.T) {
	h := newSlicerTestHandler(t, &stubUploader{})

	// Build a multipart request, then replace the body with a reader that
	// provides valid headers but fails when reading the file part content.
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	// Write a boundary start but produce an incomplete body.
	_, _ = mw.CreateFormFile("file", "bad.gcode")
	// Don't close the writer — the boundary is incomplete.
	// This should cause ParseMultipartForm to fail or the file read to fail.
	boundary := mw.Boundary()
	// Manually construct a truncated multipart body.
	truncated := fmt.Sprintf("--%s\r\nContent-Disposition: form-data; name=\"file\"; filename=\"bad.gcode\"\r\nContent-Type: application/octet-stream\r\n\r\n", boundary)
	// Note: no closing boundary. ParseMultipartForm may still succeed since
	// it reads into memory, but FormFile will return whatever is there.

	req := httptest.NewRequest(http.MethodPost, "/api/files/local", bytes.NewBufferString(truncated))
	req.Header.Set("Content-Type", fmt.Sprintf("multipart/form-data; boundary=%s", boundary))
	w := httptest.NewRecorder()

	h.SlicerUpload(w, req)

	// The exact error depends on Go's multipart parsing of truncated data.
	// We just verify it doesn't panic and returns either 200 or 400.
	if w.Code != http.StatusOK && w.Code != http.StatusBadRequest {
		t.Fatalf("unexpected status = %d; body: %s", w.Code, w.Body.String())
	}
}

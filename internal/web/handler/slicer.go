package handler

import (
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/django1982/ankerctl/internal/model"
)

func parseBoolHTTP(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

// SlicerUpload handles OctoPrint-compatible multipart file uploads.
func (h *Handler) SlicerUpload(w http.ResponseWriter, r *http.Request) {
	if h.uploadMaxBytes > 0 {
		r.Body = http.MaxBytesReader(w, r.Body, h.uploadMaxBytes)
	}

	if err := r.ParseMultipartForm(64 << 20); err != nil {
		h.writeError(w, http.StatusBadRequest, "invalid multipart form")
		return
	}
	fd, hdr, err := r.FormFile("file")
	if err != nil {
		h.writeError(w, http.StatusBadRequest, "missing file field")
		return
	}
	defer fd.Close()

	data, err := io.ReadAll(fd)
	if err != nil {
		h.writeError(w, http.StatusBadRequest, "failed to read uploaded file")
		return
	}

	startPrint := parseBoolHTTP(r.FormValue("print"))
	cfg, _ := h.loadConfig()
	userID := ""
	rateLimit := 10
	if cfg != nil {
		if cfg.Account != nil {
			userID = cfg.Account.UserID
		}
		if cfg.UploadRateMbps > 0 {
			rateLimit = cfg.UploadRateMbps
		}
	}
	if v := strings.TrimSpace(r.FormValue("upload_rate_mbps")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			rateLimit = n
		}
	}

	// Borrow ppppservice so it starts and connects before the upload begins.
	// Python parity: filetransfer.py calls pppp_open() which waits for
	// StateConnected before sending any data.
	//
	// NOTE: these borrows are NOT deferred-returned here. The actual PPPP
	// push to the printer (ft.SendFile) happens in a background goroutine
	// AFTER this handler returns the HTTP response (see below), so the
	// goroutine owns this borrow/return pair and returns it only once the
	// background transfer has actually finished. Returning it on handler
	// exit (the old behaviour) would decrement the refcount — and possibly
	// stop the services — while the background transfer is still running.
	if _, err := h.svc.Borrow("ppppservice"); err != nil {
		h.writeError(w, http.StatusServiceUnavailable, "pppp service unavailable")
		return
	}
	pppBorrowed := true
	defer func() {
		if pppBorrowed {
			h.svc.Return("ppppservice")
		}
	}()

	// Borrow filetransfer so its WorkerRun loop is active to process the request.
	if _, err := h.svc.Borrow("filetransfer"); err != nil {
		h.writeError(w, http.StatusServiceUnavailable, "file transfer service unavailable")
		return
	}
	ftBorrowed := true
	defer func() {
		if ftBorrowed {
			h.svc.Return("filetransfer")
		}
	}()

	ft, ok := h.fileTransfer()
	if !ok {
		h.writeError(w, http.StatusServiceUnavailable, "file transfer service unavailable")
		return
	}
	userName := strings.TrimSpace(r.UserAgent())
	if userName == "" {
		userName = "ankerctl"
	}
	// Archive GCode before starting the upload so the history row can store
	// the archive path immediately.  Failures are non-fatal — we log and
	// continue; the printer still gets its file.
	var archiveRelpath string
	var archiveSize int64
	if h.gcodeArchiver != nil {
		rel, sz, archErr := h.gcodeArchiver.Archive(hdr.Filename, data)
		if archErr != nil {
			h.log.Warn("slicer upload: gcode archive failed", "err", archErr)
		} else {
			archiveRelpath = rel
			archiveSize = sz
		}
	}

	// If archiving succeeded and we have a DB, back-fill the latest history
	// row for this file so that reprint works.
	if archiveRelpath != "" && h.db != nil {
		// FORGE-NOTE: We record archive info without a task_id here because
		// the MQTT task_id arrives asynchronously; SetArchiveInfo uses COALESCE
		// so it will not overwrite an existing value.
		if rowID, err := h.db.RecordStart(hdr.Filename, "", archiveRelpath, archiveSize); err != nil {
			h.log.Warn("slicer upload: failed to record history start with archive", "err", err)
		} else if rowID != 0 {
			h.log.Debug("slicer upload: archive stored in history", "row_id", rowID, "relpath", archiveRelpath)
		}
	}

	// Push the file to the printer over PPPP in the background. Real gcode
	// files routinely take well over 100s to transfer at PPPP's effective
	// throughput, and this app is normally reached through a Cloudflare
	// proxy that kills idle/slow proxied connections at 100s (HTTP 524).
	// Returning the HTTP response immediately — before the PPPP transfer
	// completes — avoids that timeout; progress/failure continue to reach
	// the frontend via the filetransfer service's existing Notify/Tap
	// pubsub, which /ws/upload already streams. This also matches real
	// OctoPrint's /api/files/local behaviour, which returns immediately and
	// transfers in the background.
	//
	// The goroutine below owns the ppppservice/filetransfer borrows made
	// above: it returns them only once SendFile has actually finished, not
	// when this handler function returns.
	pppBorrowed = false
	ftBorrowed = false
	go func() {
		defer h.svc.Return("ppppservice")
		defer h.svc.Return("filetransfer")

		// Use the filetransfer service's own lifecycle context rather than
		// the request's context: r.Context() is canceled as soon as this
		// handler returns, which would abort the transfer immediately. The
		// service's LoopContext is canceled only on service Stop/Shutdown,
		// so the transfer is still interruptible on server shutdown without
		// leaking this goroutine.
		ctx := ft.LoopContext()
		if err := ft.SendFile(ctx, hdr.Filename, userName, userID, data, rateLimit, startPrint); err != nil {
			h.log.Error("slicer upload: background PPPP transfer failed", "file", hdr.Filename, "err", err)
			if h.db != nil {
				if recErr := h.db.RecordFail(hdr.Filename, err.Error(), ""); recErr != nil {
					h.log.Warn("slicer upload: failed to record transfer failure", "err", recErr)
				}
			}
		}
	}()

	// Python parity: return effective rate and source. These are resolved
	// from config/request parameters only, so they're known immediately —
	// they don't depend on the (now-background) transfer completing.
	cfgRate := 0
	if cfg != nil {
		cfgRate = cfg.UploadRateMbps
	}
	effectiveRate, rateSource := model.ResolveUploadRateMbpsWithSource(cfgRate, 0)
	h.writeJSON(w, http.StatusOK, map[string]any{
		"status":             "ok",
		"upload_rate_mbps":   effectiveRate,
		"upload_rate_source": rateSource,
	})
}

// SlicerUploadCancel cancels the in-flight background PPPP transfer started
// by SlicerUpload or HistoryReprint, if any.
//
// POST /api/files/local/cancel
//
// Response (200): {"status":"ok"}
// Response (404): no upload currently in progress.
func (h *Handler) SlicerUploadCancel(w http.ResponseWriter, r *http.Request) {
	// filetransfer only runs while an upload holds a borrow on it (see
	// SlicerUpload/HistoryReprint), so it not being up at all means there is
	// nothing to cancel — same outward result as CancelCurrent finding no
	// in-flight upload.
	ft, ok := h.fileTransfer()
	if !ok {
		h.writeError(w, http.StatusNotFound, "no upload in progress")
		return
	}
	if !ft.CancelCurrent() {
		h.writeError(w, http.StatusNotFound, "no upload in progress")
		return
	}
	h.writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

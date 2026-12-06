package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/django1982/ankerctl/internal/config"
	"github.com/django1982/ankerctl/internal/db"
	"github.com/django1982/ankerctl/internal/logging"
	"github.com/django1982/ankerctl/internal/model"
	mqttclient "github.com/django1982/ankerctl/internal/mqtt/client"
	"github.com/django1982/ankerctl/internal/mqtt/protocol"
)

const (
	mqttStateIdle     = 0
	mqttStatePrinting = 1
	mqttStatePaused   = 2
	mqttStateAborted  = 8
)

const (
	printControlRestart = 0
	printControlPause   = 2
	printControlResume  = 3
	printControlStop    = 4
)

const (
	filamentIssueRunout     = "runout"
	filamentRunoutErrorCode = "0xFF01030001"
)

var mqttBrokerByRegion = map[string]string{
	"eu": "make-mqtt-eu.ankermake.com",
	"us": "make-mqtt.ankermake.com",
}

type mqttClient interface {
	Fetch() []mqttclient.DecodedMessage
	Command(ctx context.Context, msg any) error
	Query(ctx context.Context, msg any) error
	Disconnect(quiesce time.Duration)
}

type mqttClientFactory func(ctx context.Context) (mqttClient, error)

type eventSink interface {
	Notify(data any)
}

// MqttQueue is the core printer MQTT event service.
type MqttQueue struct {
	BaseWorker

	log *slog.Logger

	history *db.DB

	mu             sync.Mutex
	client         mqttClient
	clientFactory  mqttClientFactory
	lastQuery      time.Time
	queryInterval  time.Duration
	pollInterval   time.Duration
	printActive    bool
	pendingHistory bool
	lastFilename   string
	// activeTaskID identifies the current in-flight print job for the
	// print_history table. The MQTT protocol (ct=1000/1001/1044 payloads)
	// carries no device-provided job/task identifier, so we synthesize one
	// here: a fresh ID is generated on each genuine idle/aborted->printing
	// transition (see handleCT1000) and cleared again when the job ends.
	// Passing this through to every RecordStart/RecordFinish/RecordFail
	// call lets history.go recognize repeated calls as updates to the same
	// job instead of orphaning the row and inserting a duplicate.
	activeTaskID       string
	currentPrinterStat int
	lastMessageTime    time.Time
	stopRequested      bool
	// forceFullReset, when set via ResetOnNextStop, makes the next WorkerStop
	// perform a full state reset (including job identity) instead of the
	// default light, telemetry-only reset. See ResetOnNextStop's doc comment.
	forceFullReset         bool
	gcodeLayerCount        int
	debugLogging           bool
	lastStatePayload       map[string]any
	bedLevelingGrid        map[string]any
	printProgress          *int
	printSpeed             *int
	currentLayer           *int
	totalLayers            *int
	timeElapsed            *int
	timeRemaining          *int
	filamentIssue          string
	filamentIssueCode      string
	runoutPending          bool
	pendingStoredFilePath  string
	storedFilePreviewCache map[string]string

	// Temperature tracking (populated from ct=1003 / ct=1004 messages).
	nozzleTemp       *int
	nozzleTempTarget *int
	bedTemp          *int
	bedTempTarget    *int

	// Z-axis recoup tracking (populated from ct=1021 messages).
	// Value is in 0.01 mm steps (e.g. 13 means 0.13 mm).
	zAxisRecoup   *int
	zAxisRecoupCh chan struct{} // signaled on every ct=1021 update

	homeAssistant eventSink
	timelapse     eventSink
}

// NewMqttQueue creates a MqttQueue service.
func NewMqttQueue(cfg *config.Manager, printerIndex int, history *db.DB, ha *HomeAssistantService, timelapse eventSink) *MqttQueue {
	q := &MqttQueue{
		BaseWorker:             NewBaseWorker("mqttqueue"),
		log:                    slog.With("service", "mqttqueue"),
		history:                history,
		queryInterval:          10 * time.Second,
		pollInterval:           100 * time.Millisecond,
		currentPrinterStat:     -1,
		timelapse:              timelapse,
		bedLevelingGrid:        make(map[string]any),
		storedFilePreviewCache: make(map[string]string),
		zAxisRecoupCh:          make(chan struct{}, 1),
	}
	// Assign ha only when non-nil to avoid the typed-nil-interface trap:
	// a (*HomeAssistantService)(nil) stored in an eventSink interface is
	// not nil, so the nil-guard in forward() would not fire and Notify()
	// would panic.
	if ha != nil {
		q.homeAssistant = ha
	}
	q.clientFactory = defaultMQTTClientFactory(cfg, printerIndex)
	q.BindHooks(q)
	return q
}

func defaultMQTTClientFactory(cfgMgr *config.Manager, printerIndex int) mqttClientFactory {
	return func(ctx context.Context) (mqttClient, error) {
		if cfgMgr == nil {
			return nil, errors.New("mqttqueue: config manager is nil")
		}

		cfg, err := cfgMgr.Load()
		if err != nil {
			return nil, fmt.Errorf("mqttqueue: load config: %w", err)
		}
		if cfg == nil || cfg.Account == nil || len(cfg.Printers) == 0 {
			return nil, errors.New("mqttqueue: printer/account config missing")
		}
		if printerIndex < 0 || printerIndex >= len(cfg.Printers) {
			return nil, fmt.Errorf("mqttqueue: printer index out of range: %d", printerIndex)
		}
		printer := cfg.Printers[printerIndex]
		acct := cfg.Account

		broker := mqttBrokerByRegion[acct.Region]
		if broker == "" {
			broker = mqttBrokerByRegion["us"]
		}

		transport, err := mqttclient.NewPahoTransport(mqttclient.PahoConfig{
			Broker:   broker,
			Port:     mqttclient.DefaultBrokerPort,
			ClientID: "ankerctl-" + uuid.NewString(),
			Username: acct.MQTTUsername(),
			Password: acct.MQTTPassword(),
		})
		if err != nil {
			return nil, fmt.Errorf("mqttqueue: create transport: %w", err)
		}

		c, err := mqttclient.New(printer.SN, printer.MQTTKey, mqttclient.Config{
			Broker:    broker,
			Port:      mqttclient.DefaultBrokerPort,
			Transport: transport,
			Logger:    slog.With("service", "mqttqueue", "component", "mqtt-client"),
		})
		if err != nil {
			return nil, fmt.Errorf("mqttqueue: create client: %w", err)
		}
		if err := c.Connect(ctx); err != nil {
			return nil, fmt.Errorf("mqttqueue: connect client: %w", err)
		}
		return c, nil
	}
}

// resetPrintStateLocked clears ALL in-memory print-job state, including job
// identity (printActive, activeTaskID, lastFilename, pendingHistory,
// stopRequested, printProgress). This is only correct when we are genuinely
// no longer tracking any notion of an in-flight job: true process init, or an
// intentional restart that invalidates job identity (e.g. switching the
// active printer, logging out, or an explicit config/server reload — see
// ResetOnNextStop). It must NOT run on every transient worker restart (MQTT
// reconnect, or the service being stopped/started again by ServiceManager's
// ref-counting as WS/HTTP consumers come and go), because the printer's
// eventual genuine idle/aborted message needs printActive/activeTaskID/
// lastFilename to still be set in order to finalize the print_history row
// (see handleCT1000's idle/aborted branch and its wasActive check).
func (q *MqttQueue) resetPrintStateLocked() {
	q.printActive = false
	q.pendingHistory = false
	q.lastFilename = ""
	q.activeTaskID = ""
	q.stopRequested = false
	q.printProgress = nil
	q.resetTransientStateLocked()
}

// resetTransientStateLocked clears only connection-scoped telemetry that is
// naturally stale after a (re)connect, while preserving the fields that
// identify an in-flight print job (printActive, activeTaskID, lastFilename,
// pendingHistory, stopRequested, printProgress) so that a reconnect mid-print
// doesn't erase the job identity the eventual idle/aborted message needs to
// finalize history.
func (q *MqttQueue) resetTransientStateLocked() {
	q.currentPrinterStat = -1
	q.lastMessageTime = time.Time{}
	q.gcodeLayerCount = 0
	q.lastStatePayload = nil
	q.printSpeed = nil
	q.currentLayer = nil
	q.totalLayers = nil
	q.timeElapsed = nil
	q.timeRemaining = nil
	q.filamentIssue = ""
	q.filamentIssueCode = ""
	q.runoutPending = false
	q.pendingStoredFilePath = ""
	q.nozzleTemp = nil
	q.nozzleTempTarget = nil
	q.bedTemp = nil
	q.bedTempTarget = nil
}

// WorkerInit resets internal state. This runs exactly once, before the first
// ever WorkerStart, so a full reset (including job identity) is always
// correct here.
func (q *MqttQueue) WorkerInit() {
	q.mu.Lock()
	q.resetPrintStateLocked()
	q.mu.Unlock()
}

// ResetOnNextStop forces the next WorkerStop call to perform a full state
// reset (clearing print-job identity) instead of the default light,
// telemetry-only reset. Callers must invoke this before restarting the
// service for a reason that invalidates any in-flight job identity — e.g.
// switching the active printer or logging out — so that stale job state
// (activeTaskID/lastFilename/printActive) from the old session isn't carried
// into the new one. Do NOT call this for ordinary/transient restarts (MQTT
// reconnects, ServiceManager ref-count churn): those must preserve job
// identity so the eventual idle/aborted message can still finalize history.
func (q *MqttQueue) ResetOnNextStop() {
	q.mu.Lock()
	q.forceFullReset = true
	q.mu.Unlock()
}

// WorkerStart opens and connects an MQTT client. State is intentionally left
// to WorkerStop/WorkerInit to decide (full vs. light reset) — see
// resetPrintStateLocked's doc comment — so this only clears connection-scoped
// telemetry, never job identity.
func (q *MqttQueue) WorkerStart() error {
	c, err := q.clientFactory(q.LoopContext())
	if err != nil {
		return err
	}
	q.mu.Lock()
	q.client = c
	q.lastQuery = time.Time{}
	q.resetTransientStateLocked()
	q.mu.Unlock()
	return nil
}

// WorkerRun polls MQTT messages and dispatches by commandType.
func (q *MqttQueue) WorkerRun(ctx context.Context) error {
	ticker := time.NewTicker(q.pollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if err := q.maybeQueryStatus(ctx); err != nil {
				return ErrServiceRestartSignal
			}
			for _, msg := range q.currentClientFetch() {
				q.noteMessageTime()
				for _, obj := range msg.Objects {
					q.handlePayload(obj)
				}
			}
		}
	}
}

// WorkerStop disconnects the MQTT client. By default this performs only a
// light, telemetry-only reset so that job identity (printActive,
// activeTaskID, lastFilename, pendingHistory, stopRequested, printProgress)
// survives a transient restart — e.g. an MQTT reconnect, or the service being
// stopped/started again by ServiceManager's ref-counting as WS/HTTP consumers
// come and go — and the printer's eventual genuine idle/aborted message can
// still finalize the print_history row. Call ResetOnNextStop beforehand to
// force a full reset when the restart is intentional and invalidates any
// in-flight job identity (printer switch, logout, config/server reload).
func (q *MqttQueue) WorkerStop() {
	q.mu.Lock()
	c := q.client
	q.client = nil
	if q.forceFullReset {
		q.resetPrintStateLocked()
		q.forceFullReset = false
	} else {
		q.resetTransientStateLocked()
	}
	q.zAxisRecoup = nil
	q.mu.Unlock()
	if c != nil {
		c.Disconnect(250 * time.Millisecond)
	}
}

func (q *MqttQueue) maybeQueryStatus(ctx context.Context) error {
	q.mu.Lock()
	c := q.client
	last := q.lastQuery
	interval := q.queryInterval
	if c == nil {
		q.mu.Unlock()
		return errors.New("mqttqueue: missing mqtt client")
	}
	if !last.IsZero() && time.Since(last) < interval {
		q.mu.Unlock()
		return nil
	}
	q.lastQuery = time.Now()
	q.mu.Unlock()

	cmd := map[string]any{
		"commandType": int(protocol.MqttCmdAppQueryStatus),
		"value":       0,
	}
	if err := c.Query(ctx, cmd); err != nil {
		// Mirror Python: a failed status query is non-fatal. Log and continue;
		// the service will retry on the next queryInterval tick.
		q.log.Warn("status query failed (non-fatal, will retry)", "err", err)
	}
	return nil
}

func (q *MqttQueue) currentClientFetch() []mqttclient.DecodedMessage {
	q.mu.Lock()
	c := q.client
	q.mu.Unlock()
	if c == nil {
		return nil
	}
	return c.Fetch()
}

func (q *MqttQueue) noteMessageTime() {
	q.mu.Lock()
	q.lastMessageTime = time.Now()
	q.mu.Unlock()
}

// LastMessageTime reports the wall-clock time of the most recent decoded MQTT fetch.
func (q *MqttQueue) LastMessageTime() time.Time {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.lastMessageTime
}

// NozzleTemp returns the most recent nozzle temperature, or nil if unknown.
func (q *MqttQueue) NozzleTemp() *int {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.nozzleTemp == nil {
		return nil
	}
	v := *q.nozzleTemp
	return &v
}

// NozzleTempTarget returns the most recent nozzle target temperature, or nil if unknown.
func (q *MqttQueue) NozzleTempTarget() *int {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.nozzleTempTarget == nil {
		return nil
	}
	v := *q.nozzleTempTarget
	return &v
}

// RequestStatus triggers an immediate status query to the printer.
// This is used by the filament service to poll nozzle temperature.
func (q *MqttQueue) RequestStatus() {
	q.mu.Lock()
	c := q.client
	q.mu.Unlock()
	if c == nil {
		return
	}
	cmd := map[string]any{
		"commandType": int(protocol.MqttCmdAppQueryStatus),
		"value":       0,
	}
	if err := c.Query(context.Background(), cmd); err != nil {
		q.log.Warn("request_status query failed", "err", err)
	}
}

// normalizeTemp divides by 100 if the value exceeds 1000 (firmware sends
// 1/100th degree units sometimes). Mirrors Python _normalize_temp.
func normalizeTemp(v int) int {
	if v > 1000 {
		return v / 100
	}
	return v
}

func (q *MqttQueue) handlePayload(obj map[string]any) {
	ct, ok := asInt(obj["commandType"])
	if !ok {
		q.Notify(obj)
		return
	}

	normalized := cloneMap(obj)
	if progress, ok := extractProgress(obj); ok {
		normalized["progress"] = normalizeProgress(progress)
	}

	// Capture bed leveling grid if present.
	if ct == int(protocol.MqttCmdAutoLeveling) {
		if grid, ok := obj["grid"].(map[string]any); ok {
			q.mu.Lock()
			q.bedLevelingGrid = cloneMap(grid)
			q.mu.Unlock()
		}
	}

	if q.debugLogging {
		q.log.Debug("mqtt payload", "payload", logging.Redact(normalized))
	}

	q.Notify(normalized)

	switch ct {
	case int(protocol.MqttCmdModelDLProcess): // ct=1044
		q.handleCT1044(normalized)
	case int(protocol.MqttCmdEventNotify): // ct=1000
		q.mu.Lock()
		q.lastStatePayload = cloneMap(normalized)
		q.mu.Unlock()
		q.handleCT1000(normalized)
	case int(protocol.MqttCmdPrintSchedule): // ct=1001
		q.handlePrintSchedule(normalized)
	case int(protocol.MqttCmdNozzleTemp): // ct=1003
		q.handleNozzleTemp(normalized)
	case int(protocol.MqttCmdHotbedTemp): // ct=1004
		q.handleBedTemp(normalized)
	case int(protocol.MqttCmdPrintSpeed): // ct=1006
		q.handlePrintSpeed(normalized)
	case int(protocol.MqttCmdZAxisRecoup): // ct=1021
		q.handleZAxisRecoup(normalized)
	case int(protocol.MqttCmdModelLayer): // ct=1052
		q.handleModelLayer(normalized)
	case int(protocol.MqttCmdFilamentRunout): // ct=1085
		q.handleFilamentRunout(normalized)
	case int(protocol.MqttCmdFilamentJam): // ct=1086
		q.handleFilamentJam(normalized)
	}

	if isForwardRelevant(ct, normalized) {
		q.forward(normalized)
	}
}

func (q *MqttQueue) handleCT1044(payload map[string]any) {
	filename := extractFilename(payload)
	previewURL := extractPreviewURL(payload)
	filePath, _ := payload["filePath"].(string)
	if filePath != "" && previewURL != "" && isStoredFileSourcePath(filePath) {
		q.cacheStoredFilePreview(filePath, previewURL)
	}
	if filename == "" {
		if filePath != "" {
			filename = filepath.Base(filePath)
		}
	}
	if filename == "" {
		return
	}

	q.mu.Lock()
	q.lastFilename = filename
	shouldRecord := q.printActive && q.pendingHistory
	recordTaskID := q.activeTaskID
	q.pendingHistory = false
	q.mu.Unlock()

	if shouldRecord && q.history != nil {
		if _, err := q.history.RecordStart(filename, recordTaskID, "", 0); err != nil {
			q.log.Warn("history record start failed", "filename", filename, "err", err)
		}
	}
}

func (q *MqttQueue) handleCT1000(payload map[string]any) {
	state, ok := asInt(payload["value"])
	if !ok {
		return
	}

	var (
		changed      bool
		shouldRecord bool
		filename     string
		recordTaskID string

		// finishPending captures the data needed to close out the history
		// row for the print that was active *before* this message, when
		// this message is the idle/aborted transition that ends it. We
		// only have one history-mutating call to make per message (this
		// is the terminal state), so there is no lock-reentrancy concern
		// in making it after unlocking below.
		finishPending  bool
		finishFailed   bool
		finishReason   string
		finishFilename string
		finishTaskID   string
		finishProgress int
	)

	q.mu.Lock()
	changed = state != q.currentPrinterStat
	wasActive := q.printActive
	q.currentPrinterStat = state
	switch state {
	case mqttStatePrinting:
		if !q.printActive {
			q.printActive = true
			// Synthesize a fresh job identity for this print (see the
			// activeTaskID field doc). This is the only place a new one
			// is minted — an idle/aborted->printing transition is the
			// one event that reliably marks "a new print began".
			q.activeTaskID = "print-" + uuid.NewString()
			q.pendingStoredFilePath = ""
			if q.lastFilename != "" {
				shouldRecord = true
				filename = q.lastFilename
				recordTaskID = q.activeTaskID
			} else {
				q.pendingHistory = true
			}
		}
	case mqttStatePaused:
		q.pendingStoredFilePath = ""
		if q.runoutPending && q.filamentIssue != filamentIssueRunout {
			q.markFilamentRunoutLocked()
		}
	case mqttStateIdle, mqttStateAborted:
		if wasActive {
			finishPending = true
			finishTaskID = q.activeTaskID
			finishFilename = q.lastFilename
			if q.printProgress != nil {
				finishProgress = *q.printProgress
			}
			switch {
			case state == mqttStateAborted:
				finishFailed = true
				finishReason = "aborted"
			case q.stopRequested:
				finishFailed = true
				finishReason = "stopped"
			}
		}
		q.printActive = false
		q.pendingHistory = false
		q.stopRequested = false
		q.gcodeLayerCount = 0
		q.printProgress = nil
		q.printSpeed = nil
		q.currentLayer = nil
		q.totalLayers = nil
		q.timeElapsed = nil
		q.timeRemaining = nil
		q.activeTaskID = ""
		q.clearFilamentIssueLocked()
	}
	q.mu.Unlock()

	if changed {
		q.mu.Lock()
		lastFilename := q.lastFilename
		q.mu.Unlock()
		stateEvt := map[string]any{
			"event":    "print_state",
			"state":    state,
			"filename": lastFilename,
		}
		q.Notify(stateEvt)
		q.forward(stateEvt)
	}

	if shouldRecord && q.history != nil {
		if _, err := q.history.RecordStart(filename, recordTaskID, "", 0); err != nil {
			q.log.Warn("history record start failed", "filename", filename, "err", err)
		}
	}

	if finishPending && q.history != nil {
		if finishFailed {
			if err := q.history.RecordFail(finishFilename, finishReason, finishTaskID); err != nil {
				q.log.Warn("history record fail failed", "filename", finishFilename, "reason", finishReason, "err", err)
			}
		} else if err := q.history.RecordFinish(finishFilename, finishProgress, finishTaskID); err != nil {
			q.log.Warn("history record finish failed", "filename", finishFilename, "err", err)
		}
	}
}

func (q *MqttQueue) handlePrintSchedule(payload map[string]any) {
	var msg model.MQTTPrintSchedule
	if !decodeMQTTPayload(payload, &msg) {
		return
	}

	var (
		filename     string
		shouldRecord bool
		recordTaskID string
	)

	q.mu.Lock()
	if progress, ok := firstInt(msg.Progress, msg.PrintProgress); ok {
		v := normalizeProgress(progress)
		q.printProgress = &v
	}
	filename = firstString(msg.Name, msg.FileName, msg.Filename, msg.FileNameAlt, msg.GCode, msg.GCodeName)
	if filename != "" {
		q.lastFilename = filename
		if q.pendingStoredFilePath != "" && filepath.Base(q.pendingStoredFilePath) == filename {
			q.pendingStoredFilePath = ""
		}
		shouldRecord = q.printActive && q.pendingHistory
		if shouldRecord {
			q.pendingHistory = false
			recordTaskID = q.activeTaskID
		}
	}
	if elapsed, ok := firstInt(msg.TotalTime, msg.Elapsed, msg.ElapsedTime); ok {
		v := elapsed
		q.timeElapsed = &v
	}
	if remaining, ok := firstInt(msg.Time, msg.RemainTime, msg.Remaining, msg.RemainingTime); ok {
		v := remaining
		q.timeRemaining = &v
	}
	q.mu.Unlock()

	if shouldRecord && q.history != nil {
		if _, err := q.history.RecordStart(filename, recordTaskID, "", 0); err != nil {
			q.log.Warn("history record start failed", "filename", filename, "err", err)
		}
	}
}

func (q *MqttQueue) handlePrintSpeed(payload map[string]any) {
	var msg model.MQTTPrintSpeed
	if !decodeMQTTPayload(payload, &msg) {
		return
	}
	speed, ok := firstInt(msg.Value, msg.Speed)
	if !ok {
		return
	}
	q.mu.Lock()
	q.printSpeed = newInt(speed)
	q.mu.Unlock()
}

func (q *MqttQueue) handleModelLayer(payload map[string]any) {
	var msg model.MQTTModelLayer
	if !decodeMQTTPayload(payload, &msg) {
		return
	}
	layer, ok := firstInt(msg.Value, msg.Layer, msg.CurrentLayer, msg.RealPrintLayer)
	if !ok {
		return
	}

	q.mu.Lock()
	q.currentLayer = newInt(layer)
	if total, ok := firstInt(msg.TotalLayer, msg.Total, msg.TotalLayerAlt); ok {
		q.totalLayers = newInt(total)
	} else if q.totalLayers == nil && q.gcodeLayerCount > 0 {
		q.totalLayers = newInt(q.gcodeLayerCount)
	}
	q.mu.Unlock()
}

func (q *MqttQueue) handleFilamentRunout(payload map[string]any) {
	var msg model.MQTTFilamentError
	if !decodeMQTTPayload(payload, &msg) {
		return
	}
	if msg.ErrorCode != filamentRunoutErrorCode {
		return
	}
	q.mu.Lock()
	q.runoutPending = true
	q.mu.Unlock()
}

func (q *MqttQueue) handleFilamentJam(payload map[string]any) {
	var msg model.MQTTFilamentError
	if !decodeMQTTPayload(payload, &msg) {
		return
	}
	if msg.ErrorCode != filamentRunoutErrorCode {
		return
	}
	q.mu.Lock()
	if q.filamentIssue != filamentIssueRunout {
		q.clearFilamentRunoutPendingLocked()
	}
	q.mu.Unlock()
}

func (q *MqttQueue) handleNozzleTemp(payload map[string]any) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if current, ok := asInt(payload["currentTemp"]); ok {
		v := normalizeTemp(current)
		q.nozzleTemp = &v
	} else if current, ok := asInt(payload["value"]); ok {
		v := normalizeTemp(current)
		q.nozzleTemp = &v
	}
	if target, ok := asInt(payload["targetTemp"]); ok {
		v := normalizeTemp(target)
		q.nozzleTempTarget = &v
	} else if target, ok := asInt(payload["target"]); ok {
		v := normalizeTemp(target)
		q.nozzleTempTarget = &v
	}
}

func (q *MqttQueue) handleBedTemp(payload map[string]any) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if current, ok := asInt(payload["currentTemp"]); ok {
		v := normalizeTemp(current)
		q.bedTemp = &v
	} else if current, ok := asInt(payload["value"]); ok {
		v := normalizeTemp(current)
		q.bedTemp = &v
	}
	if target, ok := asInt(payload["targetTemp"]); ok {
		v := normalizeTemp(target)
		q.bedTempTarget = &v
	} else if target, ok := asInt(payload["target"]); ok {
		v := normalizeTemp(target)
		q.bedTempTarget = &v
	}
}

func (q *MqttQueue) handleZAxisRecoup(payload map[string]any) {
	v, ok := asInt(payload["value"])
	if !ok {
		return
	}
	q.mu.Lock()
	q.zAxisRecoup = &v
	q.mu.Unlock()
	// Signal any goroutine waiting for a readback confirmation.
	select {
	case q.zAxisRecoupCh <- struct{}{}:
	default:
	}
}

// ZAxisRecoup returns the most recent z-axis recoup value in 0.01 mm steps,
// or nil if no ct=1021 message has been received yet.
func (q *MqttQueue) ZAxisRecoup() *int {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.zAxisRecoup == nil {
		return nil
	}
	v := *q.zAxisRecoup
	return &v
}

// ZOffsetMM returns the current Z-offset in millimeters (0.01 mm resolution),
// or 0.0 and false if no ct=1021 data is available.
func (q *MqttQueue) ZOffsetMM() (float64, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.zAxisRecoup == nil {
		return 0, false
	}
	return float64(*q.zAxisRecoup) * 0.01, true
}

// SetZOffset sets the Z-offset to the given absolute value in millimeters.
// It reads the current ct=1021 value, computes the delta, sends M290 Z<delta>,
// and waits up to timeout for the printer to confirm the new value via ct=1021.
func (q *MqttQueue) SetZOffset(ctx context.Context, targetMM float64) error {
	q.mu.Lock()
	currentSteps := q.zAxisRecoup
	c := q.client
	q.mu.Unlock()

	if c == nil {
		return errors.New("mqttqueue: mqtt client not connected")
	}
	if currentSteps == nil {
		return errors.New("mqttqueue: z-offset unknown (no ct=1021 received yet)")
	}

	targetSteps := int(math.Round(targetMM / 0.01))
	deltaSteps := targetSteps - *currentSteps
	if deltaSteps == 0 {
		return nil // already at target
	}
	deltaMM := float64(deltaSteps) * 0.01

	return q.sendZOffsetDelta(ctx, deltaMM, targetSteps)
}

// NudgeZOffset adjusts the Z-offset by deltaMM (positive = up, negative = down).
// It sends M290 Z<delta> and waits for ct=1021 confirmation.
func (q *MqttQueue) NudgeZOffset(ctx context.Context, deltaMM float64) error {
	q.mu.Lock()
	currentSteps := q.zAxisRecoup
	c := q.client
	q.mu.Unlock()

	if c == nil {
		return errors.New("mqttqueue: mqtt client not connected")
	}
	if currentSteps == nil {
		return errors.New("mqttqueue: z-offset unknown (no ct=1021 received yet)")
	}

	deltaSteps := int(math.Round(deltaMM / 0.01))
	if deltaSteps == 0 {
		return nil
	}

	targetSteps := *currentSteps + deltaSteps
	return q.sendZOffsetDelta(ctx, deltaMM, targetSteps)
}

// RefreshZOffset sends a status query to the printer and waits up to 5 seconds
// for a fresh ct=1021 reply. Returns the current Z-offset in millimeters.
//
// Python reference: web/service/mqtt.py MqttQueue.refresh_z_offset
func (q *MqttQueue) RefreshZOffset(ctx context.Context) (float64, error) {
	q.mu.Lock()
	c := q.client
	// Record the current update-channel generation so we only accept values
	// that arrive after our status query — matching Python's after_seq logic.
	q.mu.Unlock()

	if c == nil {
		return 0, errors.New("mqttqueue: mqtt client not connected")
	}

	// Drain any stale notification so the first receive is definitely post-query.
	select {
	case <-q.zAxisRecoupCh:
	default:
	}

	// Send a status query to trigger a fresh ct=1021 reply from the printer.
	// Python: self._send_status_query()
	queryCmd := map[string]any{
		"commandType": int(protocol.MqttCmdAppQueryStatus),
		"value":       0,
	}
	if err := c.Query(ctx, queryCmd); err != nil {
		q.log.Warn("z-offset refresh: status query failed (non-fatal)", "err", err)
	}

	deadline, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	for {
		select {
		case <-deadline.Done():
			return 0, fmt.Errorf("mqttqueue: z-offset refresh timeout (no ct=1021 received)")
		case <-q.zAxisRecoupCh:
			q.mu.Lock()
			current := q.zAxisRecoup
			q.mu.Unlock()
			if current != nil {
				return float64(*current) * 0.01, nil
			}
		}
	}
}

func (q *MqttQueue) sendZOffsetDelta(ctx context.Context, deltaMM float64, targetSteps int) error {
	// Format delta with sign: "+0.05" or "-0.10"
	gcode := fmt.Sprintf("M290 Z%+.2f", deltaMM)

	if err := q.SendGCode(ctx, gcode); err != nil {
		return fmt.Errorf("mqttqueue: send z-offset gcode: %w", err)
	}

	// Wait for ct=1021 readback confirming the target value.
	deadline, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	for {
		select {
		case <-deadline.Done():
			return fmt.Errorf("mqttqueue: z-offset readback timeout (expected steps=%d)", targetSteps)
		case <-q.zAxisRecoupCh:
			q.mu.Lock()
			current := q.zAxisRecoup
			q.mu.Unlock()
			if current != nil && *current == targetSteps {
				return nil
			}
			// Not yet at target, keep waiting.
		}
	}
}

func (q *MqttQueue) forward(data any) {
	if q.homeAssistant != nil {
		q.homeAssistant.Notify(data)
	}
	if q.timelapse != nil {
		q.timelapse.Notify(data)
	}
}

// SendPrintControl sends a print control command over MQTT.
func (q *MqttQueue) SendPrintControl(ctx context.Context, value int) error {
	q.mu.Lock()
	c := q.client
	if value == printControlStop {
		q.stopRequested = true
	}
	q.mu.Unlock()
	if c == nil {
		return errors.New("mqttqueue: mqtt client not connected")
	}
	cmd := map[string]any{
		"commandType": int(protocol.MqttCmdPrintControl),
		"value":       value,
	}
	if err := c.Command(ctx, cmd); err != nil {
		return fmt.Errorf("mqttqueue: send print control: %w", err)
	}
	return nil
}

// RestartPrint sends print-control=restart (0).
func (q *MqttQueue) RestartPrint(ctx context.Context) error {
	return q.SendPrintControl(ctx, printControlRestart)
}

// PausePrint sends print-control=pause (2).
func (q *MqttQueue) PausePrint(ctx context.Context) error {
	return q.SendPrintControl(ctx, printControlPause)
}

// ResumePrint sends print-control=resume (3).
func (q *MqttQueue) ResumePrint(ctx context.Context) error {
	return q.SendPrintControl(ctx, printControlResume)
}

// StopPrint sends print-control=stop (4).
func (q *MqttQueue) StopPrint(ctx context.Context) error {
	return q.SendPrintControl(ctx, printControlStop)
}

// SendGCode sends raw GCode command text to the printer.
func (q *MqttQueue) SendGCode(ctx context.Context, gcode string) error {
	q.mu.Lock()
	c := q.client
	q.mu.Unlock()
	if c == nil {
		return errors.New("mqttqueue: mqtt client not connected")
	}
	lines := strings.Split(gcode, "\n")
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		cmd := map[string]any{
			"commandType": int(protocol.MqttCmdGcodeCommand),
			"cmdData":     line,
			"cmdLen":      len(line),
		}
		if err := c.Command(ctx, cmd); err != nil {
			return fmt.Errorf("mqttqueue: send gcode: %w", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	return nil
}

// SendAutoLeveling requests printer auto-leveling.
func (q *MqttQueue) SendAutoLeveling(ctx context.Context) error {
	q.mu.Lock()
	c := q.client
	q.mu.Unlock()
	if c == nil {
		return errors.New("mqttqueue: mqtt client not connected")
	}
	cmd := map[string]any{
		"commandType": int(protocol.MqttCmdAutoLeveling),
		"value":       0,
	}
	if err := c.Command(ctx, cmd); err != nil {
		return fmt.Errorf("mqttqueue: send auto-leveling: %w", err)
	}
	return nil
}

// homeAxisValue maps a validated axis name to the MQTT value used by
// ZZ_MQTT_CMD_MOVE_ZERO (ct=1026).  The firmware on the M5 homes XY as part
// of the Z-home sequence, so "all" is routed through "z" exactly as the
// official eufyMake app does.
//
// Axis mapping (confirmed against Python reference web/service/mqtt.py):
//
//	xy → value 0
//	z  → value 2  (also used for "all")
var homeAxisValue = map[string]int{
	"xy": 0,
	"z":  2,
}

// SendHome sends a MOVE_ZERO command (ct=1026) to home the specified axes.
// axis must be "all", "xy", or "z".  "all" is mapped to "z" because the
// M5 firmware homes XY as part of the Z homing sequence (identical to
// the Python send_home implementation).
func (q *MqttQueue) SendHome(ctx context.Context, axis string) error {
	axis = strings.ToLower(strings.TrimSpace(axis))
	if axis == "" || axis == "all" {
		axis = "z"
	}
	value, ok := homeAxisValue[axis]
	if !ok {
		return fmt.Errorf("mqttqueue: unsupported home axis: %q", axis)
	}

	q.mu.Lock()
	c := q.client
	q.mu.Unlock()
	if c == nil {
		return errors.New("mqttqueue: mqtt client not connected")
	}

	cmd := map[string]any{
		"commandType": int(protocol.MqttCmdMoveZero),
		"value":       value,
	}
	if err := c.Command(ctx, cmd); err != nil {
		return fmt.Errorf("mqttqueue: send home: %w", err)
	}
	return nil
}

// SetLight toggles printer light.
func (q *MqttQueue) SetLight(ctx context.Context, on bool) error {
	q.mu.Lock()
	c := q.client
	q.mu.Unlock()
	if c == nil {
		return errors.New("mqttqueue: mqtt client not connected")
	}
	v := 0
	if on {
		v = 1
	}
	cmd := map[string]any{
		"commandType": int(protocol.MqttCmdOnOffModal),
		"value":       v,
	}
	if err := c.Command(ctx, cmd); err != nil {
		return fmt.Errorf("mqttqueue: set light: %w", err)
	}
	return nil
}

// SetGCodeLayerCount stores parsed layer count from uploaded gcode.
func (q *MqttQueue) SetGCodeLayerCount(layerCount int) {
	q.mu.Lock()
	q.gcodeLayerCount = layerCount
	q.mu.Unlock()
}

// IsPrinting reports whether the print state is active.
func (q *MqttQueue) IsPrinting() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.printActive || q.currentPrinterStat == mqttStatePrinting || q.currentPrinterStat == mqttStatePaused
}

// SetDebugLogging enables/disables verbose payload logging.
func (q *MqttQueue) SetDebugLogging(enabled bool) {
	q.mu.Lock()
	q.debugLogging = enabled
	q.mu.Unlock()
}

// LastBedLevelingGrid returns the most recently received leveling grid.
func (q *MqttQueue) LastBedLevelingGrid() map[string]any {
	q.mu.Lock()
	defer q.mu.Unlock()
	return cloneMap(q.bedLevelingGrid)
}

// blGridRe matches lines like " BL-Grid-0 -0.767 -0.642 ..."
var blGridRe = regexp.MustCompile(`BL-Grid-\d+\s+([-\d.\s]+)`)

// QueryBedLeveling reads the bilinear bed-leveling grid from the printer by
// sending GCode "M420 V" and collecting ct=1043 (resData) responses for 4 s.
// Mirrors Python's _read_bed_leveling_grid / mqtt_gcode_dump("M420 V", ...).
// On success the parsed grid is persisted to bedLevelingGrid and returned.
func (q *MqttQueue) QueryBedLeveling(ctx context.Context) (map[string]any, error) {
	// Subscribe before sending so we don't miss early responses.
	var (
		mu  sync.Mutex
		buf strings.Builder
	)
	unsub := q.Tap(func(v any) {
		msg, ok := v.(map[string]any)
		if !ok {
			return
		}
		ct, _ := asInt(msg["commandType"])
		if ct != int(protocol.MqttCmdGcodeCommand) { // ct=1043
			return
		}
		// Printer may use "resData" or "cmdResult" depending on firmware revision.
		resData, _ := msg["resData"].(string)
		if resData == "" {
			resData, _ = msg["cmdResult"].(string)
		}
		if resData != "" {
			mu.Lock()
			buf.WriteString(resData)
			buf.WriteString("\n")
			mu.Unlock()
		}
	})
	defer unsub()

	if err := q.SendGCode(ctx, "M420 V"); err != nil {
		return nil, fmt.Errorf("mqttqueue: send M420 V: %w", err)
	}

	// Collect for 4 seconds (same window as Python collect_window=4.0).
	collectCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	<-collectCtx.Done()
	if ctx.Err() != nil {
		return nil, ctx.Err() // caller cancelled
	}

	mu.Lock()
	text := buf.String()
	mu.Unlock()

	grid := parseBLGrid(text)
	if len(grid) == 0 {
		return nil, errors.New("mqttqueue: no BL-Grid data in printer response")
	}

	allVals := make([]float64, 0, len(grid)*len(grid[0]))
	for _, row := range grid {
		allVals = append(allVals, row...)
	}
	minVal, maxVal := allVals[0], allVals[0]
	for _, v := range allVals[1:] {
		if v < minVal {
			minVal = v
		}
		if v > maxVal {
			maxVal = v
		}
	}
	maxCols := 0
	for _, row := range grid {
		if len(row) > maxCols {
			maxCols = len(row)
		}
	}
	result := map[string]any{
		"grid": grid,
		"min":  minVal,
		"max":  maxVal,
		"rows": len(grid),
		"cols": maxCols,
	}

	q.mu.Lock()
	q.bedLevelingGrid = result
	q.mu.Unlock()

	return result, nil
}

// parseBLGrid extracts a 2-D float slice from lines matching "BL-Grid-N x y z …".
func parseBLGrid(text string) [][]float64 {
	var grid [][]float64
	for _, line := range strings.Split(text, "\n") {
		m := blGridRe.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		fields := strings.Fields(m[1])
		row := make([]float64, 0, len(fields))
		for _, f := range fields {
			v, err := strconv.ParseFloat(f, 64)
			if err == nil {
				row = append(row, v)
			}
		}
		if len(row) > 0 {
			grid = append(grid, row)
		}
	}
	return grid
}

// SimulateEvent emits a synthetic event to subscribers and forwarding sinks.
func (q *MqttQueue) SimulateEvent(eventType string, payload map[string]any) {
	sim := map[string]any{
		"type":    eventType,
		"payload": cloneMap(payload),
	}
	q.Notify(sim)
	q.forward(sim)
}

// SnapshotState returns a best-effort current state payload for debug API.
func (q *MqttQueue) SnapshotState() map[string]any {
	q.mu.Lock()
	defer q.mu.Unlock()
	out := map[string]any{
		"is_printing":       q.printActive,
		"state":             q.currentPrinterStat,
		"pending_history":   q.pendingHistory,
		"last_filename":     q.lastFilename,
		"stop_requested":    q.stopRequested,
		"gcode_layer_count": q.gcodeLayerCount,
	}
	if q.lastStatePayload != nil {
		out["last_event"] = cloneMap(q.lastStatePayload)
	}
	if q.printProgress != nil {
		out["print_progress"] = *q.printProgress
	}
	if q.printSpeed != nil {
		out["print_speed"] = *q.printSpeed
	}
	if q.currentLayer != nil {
		out["current_layer"] = *q.currentLayer
		out["print_layer"] = formatPrintLayer(q.currentLayer, q.totalLayers)
	}
	if q.totalLayers != nil {
		out["total_layers"] = *q.totalLayers
		if _, ok := out["print_layer"]; !ok {
			out["print_layer"] = formatPrintLayer(q.currentLayer, q.totalLayers)
		}
	}
	if q.timeElapsed != nil {
		out["time_elapsed"] = *q.timeElapsed
	}
	if q.timeRemaining != nil {
		out["time_remaining"] = *q.timeRemaining
	}
	if q.runoutPending || q.filamentIssue != "" || q.filamentIssueCode != "" {
		out["filament"] = map[string]any{
			"runout_pending": q.runoutPending,
			"issue":          q.filamentIssue,
			"issue_code":     q.filamentIssueCode,
		}
	}
	// Temperature data (Python parity: get_state() returns "temperature" dict).
	tempMap := map[string]any{
		"nozzle":        q.nozzleTemp,
		"nozzle_target": q.nozzleTempTarget,
		"bed":           q.bedTemp,
		"bed_target":    q.bedTempTarget,
	}
	out["temperature"] = tempMap
	if q.zAxisRecoup != nil {
		out["z_axis_recoup"] = *q.zAxisRecoup
		out["z_offset_mm"] = float64(*q.zAxisRecoup) * 0.01
	}
	return out
}

func isForwardRelevant(commandType int, payload map[string]any) bool {
	switch commandType {
	case int(protocol.MqttCmdEventNotify),
		int(protocol.MqttCmdPrintSchedule),
		int(protocol.MqttCmdModelDLProcess),
		int(protocol.MqttCmdNozzleTemp),
		int(protocol.MqttCmdHotbedTemp),
		int(protocol.MqttCmdPrintSpeed),
		int(protocol.MqttCmdModelLayer):
		return true
	}
	_, ok := payload["progress"]
	return ok
}

func normalizeProgress(raw int) int {
	switch {
	case raw < 0:
		return 0
	case raw <= 100:
		return raw
	case raw <= 10000:
		return raw / 100
	default:
		return 100
	}
}

func extractProgress(payload map[string]any) (int, bool) {
	if v, ok := asInt(payload["progress"]); ok {
		return v, true
	}
	for k, v := range payload {
		if strings.Contains(strings.ToLower(k), "progress") {
			if progress, ok := asInt(v); ok {
				return progress, true
			}
		}
		if nested, ok := v.(map[string]any); ok {
			if p, ok := asInt(nested["progress"]); ok {
				return p, true
			}
		}
	}
	return 0, false
}

func extractFilename(payload map[string]any) string {
	for _, key := range []string{"name", "fileName", "filename", "file_name", "gcode", "gcode_name"} {
		if v, ok := payload[key].(string); ok && v != "" {
			return v
		}
	}
	return ""
}

func cloneMap(in map[string]any) map[string]any {
	if in == nil {
		return nil
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		if m, ok := v.(map[string]any); ok {
			out[k] = cloneMap(m)
			continue
		}
		if b, ok := v.([]byte); ok {
			cp := make([]byte, len(b))
			copy(cp, b)
			out[k] = cp
			continue
		}
		out[k] = v
	}
	return out
}

func decodeMQTTPayload[T any](payload map[string]any, dst *T) bool {
	if dst == nil {
		return false
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return false
	}
	if err := json.Unmarshal(data, dst); err != nil {
		return false
	}
	return true
}

func firstInt(values ...any) (int, bool) {
	for _, value := range values {
		if v, ok := asInt(value); ok {
			return v, true
		}
	}
	return 0, false
}

func firstString(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func formatPrintLayer(current, total *int) string {
	switch {
	case current == nil:
		return ""
	case total == nil:
		return strconv.Itoa(*current)
	default:
		return fmt.Sprintf("%d/%d", *current, *total)
	}
}

func newInt(v int) *int {
	return &v
}

func asInt(v any) (int, bool) {
	switch x := v.(type) {
	case int:
		return x, true
	case int8:
		return int(x), true
	case int16:
		return int(x), true
	case int32:
		return int(x), true
	case int64:
		return int(x), true
	case uint:
		return int(x), true
	case uint8:
		return int(x), true
	case uint16:
		return int(x), true
	case uint32:
		return int(x), true
	case uint64:
		return int(x), true
	case float32:
		return int(x), true
	case float64:
		return int(x), true
	case json.Number:
		i, err := x.Int64()
		if err != nil {
			return 0, false
		}
		return int(i), true
	default:
		return 0, false
	}
}

func (q *MqttQueue) clearFilamentRunoutPendingLocked() {
	q.runoutPending = false
}

func (q *MqttQueue) clearFilamentIssueLocked() {
	q.runoutPending = false
	q.filamentIssue = ""
	q.filamentIssueCode = ""
}

func (q *MqttQueue) markFilamentRunoutLocked() {
	q.clearFilamentRunoutPendingLocked()
	q.filamentIssue = filamentIssueRunout
	q.filamentIssueCode = filamentRunoutErrorCode
}

package service

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/django1982/ankerctl/internal/db"
	mqttclient "github.com/django1982/ankerctl/internal/mqtt/client"
	"github.com/django1982/ankerctl/internal/mqtt/protocol"
)

type fakeMQTTClient struct {
	mu       sync.Mutex
	queue    [][]mqttclient.DecodedMessage
	commands []map[string]any
	queries  []map[string]any
}

func (f *fakeMQTTClient) Fetch() []mqttclient.DecodedMessage {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.queue) == 0 {
		return nil
	}
	out := f.queue[0]
	f.queue = f.queue[1:]
	return out
}

func (f *fakeMQTTClient) Command(_ context.Context, msg any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.commands = append(f.commands, msg.(map[string]any))
	return nil
}

func (f *fakeMQTTClient) Query(_ context.Context, msg any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.queries = append(f.queries, msg.(map[string]any))
	return nil
}

func (f *fakeMQTTClient) Disconnect(_ time.Duration) {}

type captureSink struct {
	mu   sync.Mutex
	got  []any
	last any
}

func (c *captureSink) Notify(data any) {
	c.mu.Lock()
	c.got = append(c.got, data)
	c.last = data
	c.mu.Unlock()
}

func TestMqttQueue_StateMachineDeferredHistoryStart(t *testing.T) {
	historyDB, err := db.Open(":memory:")
	if err != nil {
		t.Fatalf("open history db: %v", err)
	}
	defer historyDB.Close()

	client := &fakeMQTTClient{
		queue: [][]mqttclient.DecodedMessage{
			{{
				Objects: []map[string]any{
					{"commandType": int(protocol.MqttCmdEventNotify), "value": 1},
				},
			}},
			{{
				Objects: []map[string]any{
					{"commandType": int(protocol.MqttCmdModelDLProcess), "filePath": "/tmp/benchy.gcode"},
				},
			}},
		},
	}

	ha := &captureSink{}
	timelapse := &captureSink{}
	q := &MqttQueue{
		BaseWorker:         NewBaseWorker("mqttqueue"),
		history:            historyDB,
		clientFactory:      func(context.Context) (mqttClient, error) { return client, nil },
		queryInterval:      time.Hour,
		pollInterval:       5 * time.Millisecond,
		currentPrinterStat: -1,
		homeAssistant:      ha,
		timelapse:          timelapse,
	}
	q.BindHooks(q)
	if err := q.WorkerStart(); err != nil {
		t.Fatalf("WorkerStart: %v", err)
	}
	defer q.WorkerStop()

	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	if err := q.WorkerRun(ctx); err != nil {
		t.Fatalf("WorkerRun: %v", err)
	}

	rows, err := historyDB.GetHistory(10, 0)
	if err != nil {
		t.Fatalf("GetHistory: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("history rows = %d, want 1", len(rows))
	}
	if rows[0].Filename != "benchy.gcode" {
		t.Fatalf("history filename = %q, want benchy.gcode", rows[0].Filename)
	}
	if rows[0].Status != "started" {
		t.Fatalf("history status = %q, want started", rows[0].Status)
	}
	if len(ha.got) == 0 || len(timelapse.got) == 0 {
		t.Fatalf("expected forwarded events to HA/timelapse, got ha=%d timelapse=%d", len(ha.got), len(timelapse.got))
	}
}

func TestNormalizeProgressFromMQTTScale(t *testing.T) {
	tests := []struct {
		in   int
		want int
	}{
		{in: -1, want: 0},
		{in: 0, want: 0},
		{in: 42, want: 42},
		{in: 9999, want: 99},
		{in: 10000, want: 100},
		{in: 5000, want: 50},
		{in: 12000, want: 100},
	}
	for _, tc := range tests {
		if got := normalizeProgress(tc.in); got != tc.want {
			t.Fatalf("normalizeProgress(%d) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

func TestExtractProgress(t *testing.T) {
	tests := []struct {
		name    string
		payload map[string]any
		want    int
		ok      bool
	}{
		{
			name:    "top level progress",
			payload: map[string]any{"progress": 42},
			want:    42,
			ok:      true,
		},
		{
			name:    "top level progress variant",
			payload: map[string]any{"printProgress": 73},
			want:    73,
			ok:      true,
		},
		{
			name:    "nested progress",
			payload: map[string]any{"job": map[string]any{"progress": 88}},
			want:    88,
			ok:      true,
		},
		{
			name:    "ignores non numeric variant before nested exact progress",
			payload: map[string]any{"progressState": "unknown", "job": map[string]any{"progress": 19}},
			want:    19,
			ok:      true,
		},
		{
			name:    "missing progress",
			payload: map[string]any{"value": 1},
			ok:      false,
		},
	}

	for _, tc := range tests {
		got, ok := extractProgress(tc.payload)
		if ok != tc.ok {
			t.Fatalf("%s: ok=%v, want %v", tc.name, ok, tc.ok)
		}
		if got != tc.want {
			t.Fatalf("%s: progress=%d, want %d", tc.name, got, tc.want)
		}
	}
}

func TestMqttQueueSendGCode_SplitsLinesAndCmdLen(t *testing.T) {
	client := &fakeMQTTClient{}
	q := &MqttQueue{client: client}

	if err := q.SendGCode(context.Background(), "M104 S200\n\nG28\n"); err != nil {
		t.Fatalf("SendGCode: %v", err)
	}

	client.mu.Lock()
	defer client.mu.Unlock()
	if len(client.commands) != 2 {
		t.Fatalf("commands=%d, want 2", len(client.commands))
	}
	first := client.commands[0]
	second := client.commands[1]
	if first["cmdData"] != "M104 S200" || first["cmdLen"] != len("M104 S200") {
		t.Fatalf("first command mismatch: %#v", first)
	}
	if second["cmdData"] != "G28" || second["cmdLen"] != len("G28") {
		t.Fatalf("second command mismatch: %#v", second)
	}
}

func TestMqttQueueSendAutoLeveling_UsesValueZero(t *testing.T) {
	client := &fakeMQTTClient{}
	q := &MqttQueue{client: client}

	if err := q.SendAutoLeveling(context.Background()); err != nil {
		t.Fatalf("SendAutoLeveling: %v", err)
	}

	client.mu.Lock()
	defer client.mu.Unlock()
	if len(client.commands) != 1 {
		t.Fatalf("commands=%d, want 1", len(client.commands))
	}
	if got := client.commands[0]["value"]; got != 0 {
		t.Fatalf("autolevel value=%v, want 0", got)
	}
}

func TestMqttQueueHandlersTrackScheduleSpeedAndLayer(t *testing.T) {
	ha := &captureSink{}
	timelapse := &captureSink{}
	q := &MqttQueue{
		BaseWorker:    NewBaseWorker("mqttqueue"),
		homeAssistant: ha,
		timelapse:     timelapse,
	}
	q.BindHooks(q)

	q.handlePayload(map[string]any{
		"commandType": int(protocol.MqttCmdPrintSchedule),
		"progress":    4200,
		"fileName":    "benchy.gcode",
		"elapsed":     120,
		"remaining":   60,
	})
	q.handlePayload(map[string]any{
		"commandType": int(protocol.MqttCmdPrintSpeed),
		"value":       250,
	})
	q.handlePayload(map[string]any{
		"commandType":      int(protocol.MqttCmdModelLayer),
		"real_print_layer": 42,
		"total_layer":      200,
	})

	snap := q.SnapshotState()
	if got := snap["last_filename"]; got != "benchy.gcode" {
		t.Fatalf("last_filename = %v, want benchy.gcode", got)
	}
	if got := snap["print_progress"]; got != 42 {
		t.Fatalf("print_progress = %v, want 42", got)
	}
	if got := snap["time_elapsed"]; got != 120 {
		t.Fatalf("time_elapsed = %v, want 120", got)
	}
	if got := snap["time_remaining"]; got != 60 {
		t.Fatalf("time_remaining = %v, want 60", got)
	}
	if got := snap["print_speed"]; got != 250 {
		t.Fatalf("print_speed = %v, want 250", got)
	}
	if got := snap["current_layer"]; got != 42 {
		t.Fatalf("current_layer = %v, want 42", got)
	}
	if got := snap["total_layers"]; got != 200 {
		t.Fatalf("total_layers = %v, want 200", got)
	}
	if got := snap["print_layer"]; got != "42/200" {
		t.Fatalf("print_layer = %v, want 42/200", got)
	}

	if len(ha.got) != 3 {
		t.Fatalf("HA forwards = %d, want 3", len(ha.got))
	}
	if len(timelapse.got) != 3 {
		t.Fatalf("timelapse forwards = %d, want 3", len(timelapse.got))
	}
}

func TestMqttQueuePrintScheduleCompletesDeferredHistoryStart(t *testing.T) {
	historyDB, err := db.Open(":memory:")
	if err != nil {
		t.Fatalf("open history db: %v", err)
	}
	defer historyDB.Close()

	q := &MqttQueue{
		BaseWorker:         NewBaseWorker("mqttqueue"),
		history:            historyDB,
		currentPrinterStat: -1,
	}
	q.BindHooks(q)

	q.handlePayload(map[string]any{
		"commandType": int(protocol.MqttCmdEventNotify),
		"value":       1,
	})
	q.handlePayload(map[string]any{
		"commandType": int(protocol.MqttCmdPrintSchedule),
		"progress":    1,
		"fileName":    "benchy.gcode",
	})

	rows, err := historyDB.GetHistory(10, 0)
	if err != nil {
		t.Fatalf("GetHistory: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("history rows = %d, want 1", len(rows))
	}
	if rows[0].Filename != "benchy.gcode" {
		t.Fatalf("history filename = %q, want benchy.gcode", rows[0].Filename)
	}
	if rows[0].Status != "started" {
		t.Fatalf("history status = %q, want started", rows[0].Status)
	}
}

// TestMqttQueue_IdleAfterPrintingRecordsFinish verifies that when the
// printer reports ct=1000 idle after an active print, the in-flight
// history row is closed out via RecordFinish (status 'finished') rather
// than being left stuck in 'started' forever. This covers the second bug
// in this fix: RecordFinish/RecordFail were previously never invoked from
// production code.
func TestMqttQueue_IdleAfterPrintingRecordsFinish(t *testing.T) {
	historyDB, err := db.Open(":memory:")
	if err != nil {
		t.Fatalf("open history db: %v", err)
	}
	defer historyDB.Close()

	q := &MqttQueue{
		BaseWorker:         NewBaseWorker("mqttqueue"),
		history:            historyDB,
		currentPrinterStat: -1,
	}
	q.BindHooks(q)

	// printing -> filename arrives -> progress update -> idle.
	q.handlePayload(map[string]any{
		"commandType": int(protocol.MqttCmdEventNotify),
		"value":       mqttStatePrinting,
	})
	q.handlePayload(map[string]any{
		"commandType": int(protocol.MqttCmdPrintSchedule),
		"progress":    42,
		"fileName":    "benchy.gcode",
	})
	q.handlePayload(map[string]any{
		"commandType": int(protocol.MqttCmdEventNotify),
		"value":       mqttStateIdle,
	})

	rows, err := historyDB.GetHistory(10, 0)
	if err != nil {
		t.Fatalf("GetHistory: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("history rows = %d, want 1 (no duplicate/stuck rows)", len(rows))
	}
	if rows[0].Status != "finished" {
		t.Fatalf("history status = %q, want finished", rows[0].Status)
	}
	if rows[0].Progress != 42 {
		t.Fatalf("history progress = %d, want 42", rows[0].Progress)
	}
	if rows[0].FinishedAt == nil {
		t.Fatalf("expected finished_at to be set")
	}
}

// TestMqttQueue_AbortedAfterPrintingRecordsFail verifies ct=1000 state 8
// (aborted) closes the active row via RecordFail with reason "aborted".
func TestMqttQueue_AbortedAfterPrintingRecordsFail(t *testing.T) {
	historyDB, err := db.Open(":memory:")
	if err != nil {
		t.Fatalf("open history db: %v", err)
	}
	defer historyDB.Close()

	q := &MqttQueue{
		BaseWorker:         NewBaseWorker("mqttqueue"),
		history:            historyDB,
		currentPrinterStat: -1,
	}
	q.BindHooks(q)

	q.handlePayload(map[string]any{
		"commandType": int(protocol.MqttCmdEventNotify),
		"value":       mqttStatePrinting,
	})
	q.handlePayload(map[string]any{
		"commandType": int(protocol.MqttCmdPrintSchedule),
		"progress":    10,
		"fileName":    "benchy.gcode",
	})
	q.handlePayload(map[string]any{
		"commandType": int(protocol.MqttCmdEventNotify),
		"value":       mqttStateAborted,
	})

	rows, err := historyDB.GetHistory(10, 0)
	if err != nil {
		t.Fatalf("GetHistory: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("history rows = %d, want 1", len(rows))
	}
	if rows[0].Status != "failed" {
		t.Fatalf("history status = %q, want failed", rows[0].Status)
	}
	if rows[0].FailureReason == nil || *rows[0].FailureReason != "aborted" {
		t.Fatalf("history failure_reason = %v, want aborted", rows[0].FailureReason)
	}
}

// TestMqttQueue_StopRequestedThenIdleRecordsFailAsStopped verifies that a
// user-initiated stop (q.stopRequested), followed by the printer settling
// into ct=1000 idle (rather than the aborted state), is still recorded as
// a failure (reason "stopped") rather than a success.
func TestMqttQueue_StopRequestedThenIdleRecordsFailAsStopped(t *testing.T) {
	historyDB, err := db.Open(":memory:")
	if err != nil {
		t.Fatalf("open history db: %v", err)
	}
	defer historyDB.Close()

	q := &MqttQueue{
		BaseWorker:         NewBaseWorker("mqttqueue"),
		history:            historyDB,
		currentPrinterStat: -1,
	}
	q.BindHooks(q)

	q.handlePayload(map[string]any{
		"commandType": int(protocol.MqttCmdEventNotify),
		"value":       mqttStatePrinting,
	})
	q.handlePayload(map[string]any{
		"commandType": int(protocol.MqttCmdPrintSchedule),
		"progress":    55,
		"fileName":    "benchy.gcode",
	})

	q.mu.Lock()
	q.stopRequested = true
	q.mu.Unlock()

	q.handlePayload(map[string]any{
		"commandType": int(protocol.MqttCmdEventNotify),
		"value":       mqttStateIdle,
	})

	rows, err := historyDB.GetHistory(10, 0)
	if err != nil {
		t.Fatalf("GetHistory: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("history rows = %d, want 1", len(rows))
	}
	if rows[0].Status != "failed" {
		t.Fatalf("history status = %q, want failed", rows[0].Status)
	}
	if rows[0].FailureReason == nil || *rows[0].FailureReason != "stopped" {
		t.Fatalf("history failure_reason = %v, want stopped", rows[0].FailureReason)
	}
}

// TestMqttQueue_IdleWithoutActivePrint_NoHistoryMutation verifies that an
// idle/aborted message that does not follow an active print (e.g. two
// consecutive idle notifications) does not create spurious history rows
// or panic — RecordFinish/RecordFail must not be invoked when nothing was
// active.
func TestMqttQueue_IdleWithoutActivePrint_NoHistoryMutation(t *testing.T) {
	historyDB, err := db.Open(":memory:")
	if err != nil {
		t.Fatalf("open history db: %v", err)
	}
	defer historyDB.Close()

	q := &MqttQueue{
		BaseWorker:         NewBaseWorker("mqttqueue"),
		history:            historyDB,
		currentPrinterStat: -1,
	}
	q.BindHooks(q)

	q.handlePayload(map[string]any{
		"commandType": int(protocol.MqttCmdEventNotify),
		"value":       mqttStateIdle,
	})
	q.handlePayload(map[string]any{
		"commandType": int(protocol.MqttCmdEventNotify),
		"value":       mqttStateIdle,
	})

	count, err := historyDB.HistoryCount()
	if err != nil {
		t.Fatalf("HistoryCount: %v", err)
	}
	if count != 0 {
		t.Fatalf("history count = %d, want 0", count)
	}
}

// TestMqttQueue_SingleHistoryRowAcrossUploadAndMQTTHandlers reproduces the
// originally reported bug end-to-end at the service layer: an upload-time
// RecordStart with no taskID (simulated directly here, mirroring
// web/handler/slicer.go), followed by the MQTT-driven ct=1000 ->
// ct=1044/ct=1001 handlers for the same filename once the printer
// actually starts, must resolve to a single history row — not a second,
// orphaning insert — and that row must be closed out (not left stuck)
// once the printer goes idle.
func TestMqttQueue_SingleHistoryRowAcrossUploadAndMQTTHandlers(t *testing.T) {
	historyDB, err := db.Open(":memory:")
	if err != nil {
		t.Fatalf("open history db: %v", err)
	}
	defer historyDB.Close()

	// Simulates web/handler/slicer.go's upload-time RecordStart call,
	// which has no taskID because the device has not reported anything
	// yet.
	if _, err := historyDB.RecordStart("benchy.gcode", "", "", 0); err != nil {
		t.Fatalf("upload-time RecordStart: %v", err)
	}

	q := &MqttQueue{
		BaseWorker:         NewBaseWorker("mqttqueue"),
		history:            historyDB,
		currentPrinterStat: -1,
	}
	q.BindHooks(q)

	// Printer starts the real print and reports the filename once it is
	// known, via both the ct=1044 (file preview/download) and ct=1001
	// (print schedule) paths.
	q.handlePayload(map[string]any{
		"commandType": int(protocol.MqttCmdEventNotify),
		"value":       mqttStatePrinting,
	})
	q.handlePayload(map[string]any{
		"commandType": int(protocol.MqttCmdModelDLProcess),
		"filePath":    "/tmp/benchy.gcode",
	})
	q.handlePayload(map[string]any{
		"commandType": int(protocol.MqttCmdPrintSchedule),
		"progress":    5,
		"fileName":    "benchy.gcode",
	})

	count, err := historyDB.HistoryCount()
	if err != nil {
		t.Fatalf("HistoryCount: %v", err)
	}
	if count != 1 {
		t.Fatalf("history count = %d, want 1 (upload row must be resumed, not duplicated)", count)
	}

	q.handlePayload(map[string]any{
		"commandType": int(protocol.MqttCmdEventNotify),
		"value":       mqttStateIdle,
	})

	rows, err := historyDB.GetHistory(10, 0)
	if err != nil {
		t.Fatalf("GetHistory: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("history rows = %d, want 1", len(rows))
	}
	if rows[0].Status != "finished" {
		t.Fatalf("history status = %q, want finished (not stuck in 'started')", rows[0].Status)
	}
}

func TestMqttQueueFilamentRunoutHandlers(t *testing.T) {
	q := &MqttQueue{
		BaseWorker:         NewBaseWorker("mqttqueue"),
		currentPrinterStat: -1,
	}
	q.BindHooks(q)

	runout := map[string]any{
		"commandType": int(protocol.MqttCmdFilamentRunout),
		"errorCode":   filamentRunoutErrorCode,
	}
	jam := map[string]any{
		"commandType": int(protocol.MqttCmdFilamentJam),
		"errorCode":   filamentRunoutErrorCode,
	}

	q.handlePayload(runout)
	snap := q.SnapshotState()
	filament, ok := snap["filament"].(map[string]any)
	if !ok {
		t.Fatalf("filament snapshot missing after runout: %#v", snap)
	}
	if got := filament["runout_pending"]; got != true {
		t.Fatalf("runout_pending = %v, want true", got)
	}

	q.handlePayload(jam)
	snap = q.SnapshotState()
	if _, ok := snap["filament"]; ok {
		t.Fatalf("filament snapshot should clear pending jam ack, got %#v", snap["filament"])
	}

	q.handlePayload(runout)
	q.handlePayload(map[string]any{
		"commandType": int(protocol.MqttCmdEventNotify),
		"value":       2,
	})
	snap = q.SnapshotState()
	filament, ok = snap["filament"].(map[string]any)
	if !ok {
		t.Fatalf("filament snapshot missing after pause promotion: %#v", snap)
	}
	if got := filament["runout_pending"]; got != false {
		t.Fatalf("runout_pending = %v, want false", got)
	}
	if got := filament["issue"]; got != filamentIssueRunout {
		t.Fatalf("issue = %v, want %q", got, filamentIssueRunout)
	}
	if got := filament["issue_code"]; got != filamentRunoutErrorCode {
		t.Fatalf("issue_code = %v, want %q", got, filamentRunoutErrorCode)
	}

	q.handlePayload(jam)
	snap = q.SnapshotState()
	filament, ok = snap["filament"].(map[string]any)
	if !ok || filament["issue"] != filamentIssueRunout {
		t.Fatalf("active runout should survive jam ack, got %#v", snap["filament"])
	}

	q.handlePayload(map[string]any{
		"commandType": int(protocol.MqttCmdEventNotify),
		"value":       0,
	})
	snap = q.SnapshotState()
	if _, ok := snap["filament"]; ok {
		t.Fatalf("filament snapshot should clear on idle, got %#v", snap["filament"])
	}
}

// TestMqttQueue_ReconnectMidPrint_FinalizesHistoryOnEventualIdle reproduces
// the real-world bug: WorkerStop/WorkerStart fire on every MQTT (re)connect
// (confirmed via production logs — the service is also stopped/started by
// ServiceManager's ref-counting whenever the last WS/HTTP consumer
// disconnects and a new one reconnects), well before the printer's genuine
// idle/aborted message arrives. Before the fix, WorkerStop unconditionally
// wiped printActive/activeTaskID/lastFilename, so handleCT1000's
// wasActive check was already false by the time the real idle message
// showed up and RecordFinish never ran — leaving the print_history row
// stuck at status "started" forever. This test drives WorkerStart ->
// print -> WorkerStop (reconnect, no ResetOnNextStop) -> WorkerStart again
// -> idle, and asserts the row still gets finalized.
func TestMqttQueue_ReconnectMidPrint_FinalizesHistoryOnEventualIdle(t *testing.T) {
	historyDB, err := db.Open(":memory:")
	if err != nil {
		t.Fatalf("open history db: %v", err)
	}
	defer historyDB.Close()

	client := &fakeMQTTClient{}
	q := &MqttQueue{
		BaseWorker:         NewBaseWorker("mqttqueue"),
		history:            historyDB,
		clientFactory:      func(context.Context) (mqttClient, error) { return client, nil },
		currentPrinterStat: -1,
	}
	q.BindHooks(q)

	if err := q.WorkerStart(); err != nil {
		t.Fatalf("initial WorkerStart: %v", err)
	}

	q.handlePayload(map[string]any{
		"commandType": int(protocol.MqttCmdEventNotify),
		"value":       mqttStatePrinting,
	})
	q.handlePayload(map[string]any{
		"commandType": int(protocol.MqttCmdPrintSchedule),
		"progress":    33,
		"fileName":    "benchy.gcode",
	})

	// Simulate a mid-print MQTT (re)connect: WorkerStop then WorkerStart,
	// exactly as the framework does on every reconnect / ref-count churn.
	// Nobody calls ResetOnNextStop here, mirroring the automatic/transient
	// case (as opposed to an intentional printer switch or logout).
	q.WorkerStop()
	if err := q.WorkerStart(); err != nil {
		t.Fatalf("post-reconnect WorkerStart: %v", err)
	}

	// Job identity must have survived the reconnect.
	q.mu.Lock()
	active := q.printActive
	taskID := q.activeTaskID
	filename := q.lastFilename
	q.mu.Unlock()
	if !active {
		t.Fatalf("printActive should survive a reconnect mid-print")
	}
	if taskID == "" {
		t.Fatalf("activeTaskID should survive a reconnect mid-print")
	}
	if filename != "benchy.gcode" {
		t.Fatalf("lastFilename = %q, want benchy.gcode to survive a reconnect mid-print", filename)
	}

	// The printer's genuine idle message now arrives, after the reconnect.
	q.handlePayload(map[string]any{
		"commandType": int(protocol.MqttCmdEventNotify),
		"value":       mqttStateIdle,
	})

	rows, err := historyDB.GetHistory(10, 0)
	if err != nil {
		t.Fatalf("GetHistory: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("history rows = %d, want 1 (no duplicate row from the reconnect)", len(rows))
	}
	if rows[0].Status != "finished" {
		t.Fatalf("history status = %q, want finished (row must not be stuck in 'started' after a reconnect)", rows[0].Status)
	}
	if rows[0].FinishedAt == nil {
		t.Fatalf("expected finished_at to be set after the post-reconnect idle message")
	}
	if rows[0].Progress != 33 {
		t.Fatalf("history progress = %d, want 33", rows[0].Progress)
	}
}

// TestMqttQueue_ResetOnNextStop_DiscardsJobIdentity verifies the escape
// hatch used for intentional restarts (printer switch, logout, config/
// server reload — see ServiceManager.RestartAll): calling ResetOnNextStop
// before WorkerStop forces a full reset, so job identity from the old
// session does not leak into the new one and a stray idle message
// afterwards does not spuriously finalize the old row a second time.
func TestMqttQueue_ResetOnNextStop_DiscardsJobIdentity(t *testing.T) {
	historyDB, err := db.Open(":memory:")
	if err != nil {
		t.Fatalf("open history db: %v", err)
	}
	defer historyDB.Close()

	client := &fakeMQTTClient{}
	q := &MqttQueue{
		BaseWorker:         NewBaseWorker("mqttqueue"),
		history:            historyDB,
		clientFactory:      func(context.Context) (mqttClient, error) { return client, nil },
		currentPrinterStat: -1,
	}
	q.BindHooks(q)

	if err := q.WorkerStart(); err != nil {
		t.Fatalf("initial WorkerStart: %v", err)
	}

	q.handlePayload(map[string]any{
		"commandType": int(protocol.MqttCmdEventNotify),
		"value":       mqttStatePrinting,
	})
	q.handlePayload(map[string]any{
		"commandType": int(protocol.MqttCmdPrintSchedule),
		"progress":    10,
		"fileName":    "benchy.gcode",
	})

	// Intentional restart: e.g. the user switched the active printer.
	q.ResetOnNextStop()
	q.WorkerStop()
	if err := q.WorkerStart(); err != nil {
		t.Fatalf("post-reset WorkerStart: %v", err)
	}

	q.mu.Lock()
	active := q.printActive
	taskID := q.activeTaskID
	filename := q.lastFilename
	q.mu.Unlock()
	if active {
		t.Fatalf("printActive should be cleared after ResetOnNextStop")
	}
	if taskID != "" {
		t.Fatalf("activeTaskID should be cleared after ResetOnNextStop, got %q", taskID)
	}
	if filename != "" {
		t.Fatalf("lastFilename should be cleared after ResetOnNextStop, got %q", filename)
	}

	// A stray idle message from whatever is now connected must not touch
	// the old (already-abandoned) row.
	q.handlePayload(map[string]any{
		"commandType": int(protocol.MqttCmdEventNotify),
		"value":       mqttStateIdle,
	})

	rows, err := historyDB.GetHistory(10, 0)
	if err != nil {
		t.Fatalf("GetHistory: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("history rows = %d, want 1", len(rows))
	}
	if rows[0].Status != "started" {
		t.Fatalf("history status = %q, want started (ResetOnNextStop discards job identity, so the old row is simply abandoned, not finalized)", rows[0].Status)
	}
}
